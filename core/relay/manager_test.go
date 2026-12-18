package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testCtx(t testing.TB) *schemas.BifrostContext {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	t.Cleanup(ctx.Cancel)
	return ctx
}

// fakePipeline records what the hooks saw and can refuse a call in the pre-hook.
type fakePipeline struct {
	mu        sync.Mutex
	pre       []*schemas.BifrostRelayRequest
	post      []*schemas.BifrostRelayResponse
	postErr   []*schemas.BifrostError
	deny      *schemas.BifrostError
	denyAfter time.Duration                      // how long the refusing pre-hook takes
	preDelay  time.Duration                      // how long an admitting pre-hook takes
	recover   *schemas.BifrostRelayResponse      // replaces an error in the post-hook
	drop      bool                               // the post-hook clears the response
	rewrite   func(*schemas.BifrostRelayRequest) // edits the request in place, as a pre-hook may
}

func (f *fakePipeline) RunRelayPreHooks(_ *schemas.BifrostContext, req *schemas.BifrostRelayRequest, entered func(int)) (*schemas.BifrostRelayRequest, *schemas.RelayPluginShortCircuit, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pre = append(f.pre, req)
	entered(1)
	if f.deny != nil {
		time.Sleep(f.denyAfter)
		return req, &schemas.RelayPluginShortCircuit{Error: f.deny}, 1
	}
	time.Sleep(f.preDelay)
	if f.rewrite != nil {
		f.rewrite(req)
	}
	return req, nil, 1
}

func (f *fakePipeline) RunRelayPostHooks(_ *schemas.BifrostContext, resp *schemas.BifrostRelayResponse, bErr *schemas.BifrostError, _ int) (*schemas.BifrostRelayResponse, *schemas.BifrostError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.post = append(f.post, resp)
	f.postErr = append(f.postErr, bErr)
	if bErr != nil && f.recover != nil {
		return f.recover, nil
	}
	if f.drop {
		return nil, nil
	}
	return resp, bErr
}

func newTestManager(t testing.TB, cfg *schemas.RelayConfig) (*Manager, *fakePipeline) {
	t.Helper()
	m := NewManager(nil, nil)
	pipeline := &fakePipeline{}
	m.SetPluginPipeline(func() PluginPipeline { return pipeline }, func(PluginPipeline) {})
	// Every job id was started unless a test says otherwise.
	m.SetJobLookup(func(context.Context, string, string, string) (bool, error) { return true, nil })
	require.NoError(t, m.Upsert(cfg))
	return m, pipeline
}

func bearerConfig(name, baseURL string) *schemas.RelayConfig {
	return &schemas.RelayConfig{
		Name:       name,
		BaseURL:    baseURL,
		Auth:       schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
		Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar("sk-endpoint")},
	}
}

// recordingProxy is a forward proxy for absolute-form requests that records each target host.
func recordingProxy(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var hosts []string
	transport := &http.Transport{Proxy: nil}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.IsAbs() {
			http.Error(w, "absolute-form request required", http.StatusBadRequest)
			return
		}
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		mu.Unlock()
		out, err := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		out.Header = r.Header.Clone()
		resp, err := transport.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), hosts...)
	}
}

// A relay's proxy_config follows the provider rule: no proxy_config, type "none" and an empty type
// all mean "not configured", so the relay inherits the global proxy when there is one and connects
// directly when there is none. Only a relay's own http/socks5/environment proxy overrides the
// global proxy, and environment variables apply only to type "environment".
func TestRelayProxyConfigFollowsProviderRule(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(upstream.Close)
	upstreamHost := strings.TrimPrefix(upstream.URL, "http://")
	global, globalHits := recordingProxy(t)
	own, ownHits := recordingProxy(t)
	withGlobal := func() (*schemas.ProxyConfig, error) {
		return &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(global.URL)}, nil
	}

	cases := []struct {
		name      string
		proxy     *schemas.ProxyConfig
		global    func() (*schemas.ProxyConfig, error)
		viaGlobal bool
		viaOwn    bool
	}{
		{name: "no proxy_config inherits the global proxy", global: withGlobal, viaGlobal: true},
		{name: "type none inherits the global proxy", proxy: &schemas.ProxyConfig{Type: schemas.NoProxy}, global: withGlobal, viaGlobal: true},
		{name: "an empty type inherits the global proxy", proxy: &schemas.ProxyConfig{}, global: withGlobal, viaGlobal: true},
		{name: "an own http proxy wins over the global proxy", proxy: &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(own.URL)}, global: withGlobal, viaOwn: true},
		{name: "type none with no global proxy connects directly", proxy: &schemas.ProxyConfig{Type: schemas.NoProxy}},
		{name: "no proxy_config and no global proxy connects directly"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(nil, nil)
			pipeline := &fakePipeline{}
			m.SetPluginPipeline(func() PluginPipeline { return pipeline }, func(PluginPipeline) {})
			if tc.global != nil {
				m.SetGlobalProxy(tc.global)
			}
			name := fmt.Sprintf("proxied-%d", i)
			cfg := bearerConfig(name, upstream.URL)
			cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/**"}}
			cfg.ProxyConfig = tc.proxy
			require.NoError(t, m.Upsert(cfg))
			beforeGlobal, beforeOwn := len(globalHits()), len(ownHits())
			res, bErr := m.Serve(testCtx(t), Request{Endpoint: name, Method: "POST", Path: "/x", Headers: map[string]string{}})
			require.Nil(t, bErr)
			require.NotNil(t, res.Response)
			require.Equal(t, http.StatusOK, res.Response.StatusCode)
			gotGlobal := len(globalHits()) - beforeGlobal
			gotOwn := len(ownHits()) - beforeOwn
			assert.Equal(t, tc.viaGlobal, gotGlobal == 1, "went through the global proxy")
			assert.Equal(t, tc.viaOwn, gotOwn == 1, "went through the relay's own proxy")
			if tc.viaGlobal {
				assert.Equal(t, upstreamHost, globalHits()[len(globalHits())-1])
			}
		})
	}
}

// spanRecorder records the attributes and end status of every span, by name; the root span is
// "root", which is what the context's stamps (upstream latency, stream overhead) write to.
type spanRecorder struct {
	schemas.NoOpTracer
	mu     sync.Mutex
	attrs  map[string]map[string]any
	status map[string]schemas.SpanStatus
}

func newSpanRecorder() *spanRecorder {
	return &spanRecorder{attrs: map[string]map[string]any{}, status: map[string]schemas.SpanStatus{}}
}

func (r *spanRecorder) StartSpan(ctx context.Context, name string, _ schemas.SpanKind) (context.Context, schemas.SpanHandle) {
	return ctx, name
}

func (r *spanRecorder) GetSpanHandleByID(_ string, spanID *string) schemas.SpanHandle {
	if spanID == nil {
		return "root"
	}
	return *spanID
}

func (r *spanRecorder) SetAttribute(h schemas.SpanHandle, key string, value any) {
	name, _ := h.(string)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.attrs[name] == nil {
		r.attrs[name] = map[string]any{}
	}
	r.attrs[name][key] = value
}

func (r *spanRecorder) EndSpan(h schemas.SpanHandle, status schemas.SpanStatus, _ string) {
	name, _ := h.(string)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status[name] = status
}

func (r *spanRecorder) attr(span, key string) any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attrs[span][key]
}

func tracedCtx(t *testing.T, rec *spanRecorder) *schemas.BifrostContext {
	ctx := testCtx(t)
	ctx.SetValue(schemas.BifrostContextKeyTracer, schemas.Tracer(rec))
	ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-relay")
	return ctx
}

// The last bytes of a reply are returned before EOF, never together with it, and the post-hooks
// run only once the reader has taken them; a reader that closes before reading EOF ends the stream
// as cancelled. (The gateway reads ahead of its caller, so this is about the reader, not the caller.)
func TestStreamReturnsLastBytesBeforeEOF(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", "15")
		_, _ = io.WriteString(w, "data: {\"a\":1}\n\n")
	}))
	t.Cleanup(upstream.Close)
	cfg := bearerConfig("last", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/s", Stream: schemas.Ptr(true)}}

	m, pipeline := newTestManager(t, cfg)
	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "last", Method: "POST", Path: "/s", Headers: map[string]string{}})
	require.Nil(t, bErr)
	require.NotNil(t, res.Stream)
	buf := make([]byte, 1024)
	n, err := res.Stream.Read(buf)
	require.NoError(t, err, "the last bytes come without EOF")
	require.Equal(t, 15, n)
	require.Empty(t, pipeline.post, "the post-hooks wait until the reader asks for more after the last bytes")
	n, err = res.Stream.Read(buf)
	require.Equal(t, io.EOF, err)
	require.Zero(t, n)
	require.Len(t, pipeline.post, 1)
	require.Nil(t, pipeline.postErr[0])
	require.NoError(t, res.Stream.Close())

	// A reader that closes before reading EOF ends the stream as cancelled.
	m2, pipeline2 := newTestManager(t, cfg)
	res, bErr = m2.Serve(testCtx(t), Request{Endpoint: "last", Method: "POST", Path: "/s", Headers: map[string]string{}})
	require.Nil(t, bErr)
	_, err = res.Stream.Read(buf)
	require.NoError(t, err)
	require.NoError(t, res.Stream.Close())
	require.Len(t, pipeline2.postErr, 1)
	require.NotNil(t, pipeline2.postErr[0])
	assert.Equal(t, schemas.RequestCancelled, *pipeline2.postErr[0].Error.Type)
}

// An upstream error on a streaming route is streamed with the upstream's status, as a passthrough
// stream is, and the post-hooks see the error status once it ends.
func TestStreamedRouteStreamsUpstreamError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "data: {\"error\":\"slow down\"}\n\n")
	}))
	t.Cleanup(upstream.Close)
	cfg := bearerConfig("err", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/s", Stream: schemas.Ptr(true)}}
	m, pipeline := newTestManager(t, cfg)
	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "err", Method: "POST", Path: "/s", Headers: map[string]string{}})
	require.Nil(t, bErr)
	require.NotNil(t, res.Stream, "an error reply on a streaming route is streamed")
	assert.Equal(t, http.StatusTooManyRequests, res.Stream.StatusCode)
	body, err := io.ReadAll(res.Stream)
	require.NoError(t, err)
	assert.Contains(t, string(body), "slow down")
	require.NoError(t, res.Stream.Close())
	require.Len(t, pipeline.post, 1)
	assert.Equal(t, http.StatusTooManyRequests, pipeline.post[0].StatusCode)
}

// A relay that cannot reach its upstream fails as an LLM call does: 502 provider_connection_failed,
// timed from the start of the call (the pre-hooks included), and named as a relay request.
func TestRelayTransportFailureMatchesLLM(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	cfg := bearerConfig("dead", deadURL)
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/x"}}
	m, pipeline := newTestManager(t, cfg)
	pipeline.preDelay = 60 * time.Millisecond
	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "dead", Method: "POST", Path: "/x", Headers: map[string]string{}})
	require.NotNil(t, bErr)
	assert.Equal(t, http.StatusBadGateway, bErr.EffectiveHTTPStatus())
	assert.Equal(t, schemas.ErrorTypeProviderConnectionFailed, schemas.ClassifyErrorType(bErr, schemas.RelayRequest))
	assert.Equal(t, schemas.RelayRequest, bErr.ExtraFields.RequestType)
	assert.GreaterOrEqual(t, bErr.ExtraFields.Latency, int64(60), "the error is timed from the start of the call, not the upstream attempt")
}

// The relay span carries the call's whole duration (a refused call included), the upstream time
// in fractional milliseconds, and the error classified as LLM errors are; a streamed call stamps
// the stream's own work on the root span, as an LLM stream does.
func TestRelaySpanTimingAndClassification(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 3; i++ {
			_, _ = io.WriteString(w, `data: {"usage":{"credits":2}}`+"\n\n")
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(upstream.Close)
	cfg := bearerConfig("spanned", upstream.URL)
	cfg.Usage = &schemas.RelayUsageConfig{CostPath: "usage.credits"}
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/s", Stream: schemas.Ptr(true)}}

	t.Run("refused call", func(t *testing.T) {
		m, pipeline := newTestManager(t, cfg)
		status := http.StatusPaymentRequired
		pipeline.deny = &schemas.BifrostError{StatusCode: &status, Error: &schemas.ErrorField{Message: "budget exceeded"}, ExtraFields: schemas.BifrostErrorExtraFields{ErrorType: schemas.ErrorTypePolicyBudgetExceeded}}
		pipeline.denyAfter = 40 * time.Millisecond
		rec := newSpanRecorder()
		_, bErr := m.Serve(tracedCtx(t, rec), Request{Endpoint: "spanned", Method: "POST", Path: "/s", Headers: map[string]string{}})
		require.NotNil(t, bErr)
		assert.Equal(t, string(schemas.ErrorTypePolicyBudgetExceeded), rec.attr("relay.spanned", schemas.AttrErrorTypeSpec), "the decision, not a bare 402")
		assert.Equal(t, false, rec.attr("relay.spanned", schemas.AttrBifrostRelayStreamed), "a call that got no reply was not streamed, whatever the route's mode")
		duration, _ := rec.attr("relay.spanned", schemas.AttrBifrostRelayDurationMs).(float64)
		assert.GreaterOrEqual(t, duration, 40.0, "a refused call records the time the pre-hooks held it")
	})
	t.Run("upstream error status is classified", func(t *testing.T) {
		limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "data: {\"error\":\"slow down\"}\n\n")
		}))
		t.Cleanup(limited.Close)
		limitedCfg := bearerConfig("limited", limited.URL)
		limitedCfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/s", Stream: schemas.Ptr(true)}}
		m, _ := newTestManager(t, limitedCfg)
		rec := newSpanRecorder()
		res, bErr := m.Serve(tracedCtx(t, rec), Request{Endpoint: "limited", Method: "POST", Path: "/s", Headers: map[string]string{}})
		require.Nil(t, bErr)
		_, _ = io.ReadAll(res.Stream)
		require.NoError(t, res.Stream.Close())
		assert.Equal(t, string(schemas.ErrorTypeProviderRateLimited), rec.attr("relay.limited", schemas.AttrErrorTypeSpec), "a failure class, as an LLM provider's 429 is labelled, not the bare code")
	})
	t.Run("streamed call", func(t *testing.T) {
		m, _ := newTestManager(t, cfg)
		rec := newSpanRecorder()
		res, bErr := m.Serve(tracedCtx(t, rec), Request{Endpoint: "spanned", Method: "POST", Path: "/s", Headers: map[string]string{}})
		require.Nil(t, bErr)
		_, _ = io.ReadAll(res.Stream)
		require.NoError(t, res.Stream.Close())
		upstreamMs, ok := rec.attr("relay.spanned", schemas.AttrBifrostRelayUpstreamDurationMs).(float64)
		assert.True(t, ok, "upstream time is fractional milliseconds")
		assert.Greater(t, upstreamMs, 0.0)
		_, parsed := rec.attr("root", schemas.AttrBifrostStreamParseMs).(float64)
		assert.True(t, parsed, "the stream's event parsing is stamped on the root span, as for an LLM stream")
	})
}

func TestUpsertValidatesEndpoint(t *testing.T) {
	m := NewManager(nil, nil)
	cfg := bearerConfig("tavily", "https://search.example.com")
	require.NoError(t, m.Upsert(cfg))
	assert.Equal(t, []string{"tavily"}, m.Names())

	bad := bearerConfig("bad name", "https://search.example.com")
	assert.ErrorContains(t, m.Upsert(bad), "name")
	for _, dot := range []string{".", ".."} {
		assert.ErrorContains(t, m.Upsert(bearerConfig(dot, "https://search.example.com")), "name", "%q is a dot segment no route can reach", dot)
	}

	noCred := bearerConfig("nocred", "https://search.example.com")
	noCred.Credential = nil
	assert.ErrorContains(t, m.Upsert(noCred), "credential.value is required")

	keyless := bearerConfig("keyless", "https://search.example.com")
	keyless.Auth.Type, keyless.Credential = schemas.RelayAuthNone, nil
	require.NoError(t, m.Upsert(keyless), "auth none needs no credential")

	sigv4 := bearerConfig("textract", "https://textract.example.com")
	sigv4.Auth = schemas.RelayAuthConfig{Type: schemas.RelayAuthAWSSigV4, AWS: &schemas.RelayAWSAuthConfig{Service: "textract"}}
	sigv4.Credential = &schemas.RelayCredential{AWS: &schemas.RelayAWSCredential{}}
	assert.ErrorContains(t, m.Upsert(sigv4), "credential.aws.region")

	relative := bearerConfig("rel", "/v1")
	assert.ErrorContains(t, m.Upsert(relative), "base_url")

	m.RemoveRuntime("tavily")
	assert.Equal(t, []string{"keyless"}, m.Names())
}

func TestServeBufferedPricesAndInjectsCredential(t *testing.T) {
	var gotAuth, gotPath, gotQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath, gotQuery = r.Header.Get("Authorization"), r.URL.Path, r.URL.RawQuery
		time.Sleep(5 * time.Millisecond) // so the upstream socket time is visible on the response
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[1,2,3],"usage":{"credits":4}}`)
	}))
	defer upstream.Close()

	cfg := bearerConfig("tavily", upstream.URL+"/base")
	cfg.Usage = &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.001), UnitsPath: "usage.credits", CostPerUnit: schemas.Ptr(0.008)}
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/search"},
		{Method: "POST", Path: "/extract", Usage: &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.0), CostPerUnit: schemas.Ptr(0.016)}},
		{Method: "GET", Path: "/usage"},
	}
	m, pipeline := newTestManager(t, cfg)

	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: "POST", Path: "/search", RawQuery: "q=1", Headers: map[string]string{"authorization": "Bearer caller", "content-type": "application/json"}, Body: []byte(`{"query":"x"}`)})
	require.Nil(t, bErr)
	require.NotNil(t, res.Response)
	assert.Equal(t, "Bearer sk-endpoint", gotAuth, "the endpoint credential replaces the caller's")
	assert.Equal(t, "/base/search", gotPath, "the path is pinned under base_url")
	assert.Equal(t, "q=1", gotQuery)
	require.NotNil(t, res.Response.Usage)
	assert.InDelta(t, 0.001+4*0.008, res.Response.Usage.Cost, 1e-12, "fee + credits * rate")

	res, bErr = m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: "POST", Path: "/extract", Headers: map[string]string{}})
	require.Nil(t, bErr)
	assert.InDelta(t, 4*0.016, res.Response.Usage.Cost, 1e-12, "the route overrides the rate and waives the fee, inheriting the units path")

	res, bErr = m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: "GET", Path: "/usage", Headers: map[string]string{}})
	require.Nil(t, bErr)
	assert.Nil(t, res.Response.Usage, "a GET is not billable by default: not counted")

	_, bErr = m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: "POST", Path: "/crawl", Headers: map[string]string{}})
	require.NotNil(t, bErr)
	assert.Equal(t, http.StatusNotFound, *bErr.StatusCode, "an unlisted route is refused")

	require.Len(t, pipeline.pre, 3, "a refused route reaches no hook")
	assert.Equal(t, "/search", pipeline.pre[0].RoutePath)
	assert.True(t, pipeline.pre[0].Billable)
	require.Len(t, pipeline.post, 3)
	assert.Equal(t, "tavily", pipeline.post[0].RelayName)
	assert.GreaterOrEqual(t, pipeline.post[0].UpstreamLatency, int64(5), "the upstream socket time is accumulated on the context, as for an LLM call")
	assert.GreaterOrEqual(t, pipeline.post[0].Latency, pipeline.post[0].UpstreamLatency, "latency covers the whole call, so Bifrost's own time is the difference")
}

func TestServeUnknownRelay(t *testing.T) {
	cfg := bearerConfig("known", "https://example.com")
	cfg.SkipRouteCheck = true
	m, _ := newTestManager(t, cfg)
	for _, name := range []string{"missing"} {
		_, bErr := m.Serve(testCtx(t), Request{Endpoint: name, Method: "POST", Path: "/", Headers: map[string]string{}})
		require.NotNil(t, bErr)
		assert.Equal(t, http.StatusNotFound, *bErr.StatusCode)
	}
}

func TestServeDeniedByPreHookNeverCallsUpstream(t *testing.T) {
	called := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer upstream.Close()
	cfg := bearerConfig("tavily", upstream.URL)
	cfg.SkipRouteCheck = true
	m, pipeline := newTestManager(t, cfg)
	pipeline.deny = statusError(http.StatusForbidden, "virtual key may not use relay tavily")
	pipeline.denyAfter = 5 * time.Millisecond

	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: "POST", Path: "/search", Headers: map[string]string{}})
	require.NotNil(t, bErr)
	assert.Equal(t, http.StatusForbidden, *bErr.StatusCode)
	assert.False(t, called)
	require.Len(t, pipeline.postErr, 1, "the post-hooks still observe the refusal")
	assert.GreaterOrEqual(t, pipeline.postErr[0].ExtraFields.Latency, int64(5), "a refusal records the time the call spent in Bifrost, like an LLM short-circuit")
}

func TestServeStreamObservesUsageAndRunsPostHookOnce(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for i, event := range []string{`{"delta":"a"}`, `{"delta":"b","usage":{"in":3}}`, `{"usage":{"in":3,"out":7}}`} {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
			if i == 0 {
				flusher.Flush()
			}
		}
	}))
	defer upstream.Close()
	cfg := bearerConfig("llm", upstream.URL)
	cfg.Usage = &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.002), InputTokensPath: "usage.in", OutputTokensPath: "usage.out"}
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/chat", Stream: schemas.Ptr(true)}}
	m, pipeline := newTestManager(t, cfg)

	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "llm", Method: "POST", Path: "/chat", Headers: map[string]string{}})
	require.Nil(t, bErr)
	require.NotNil(t, res.Stream)
	body, err := io.ReadAll(res.Stream)
	require.NoError(t, err)
	require.NoError(t, res.Stream.Close())
	assert.Equal(t, 3, strings.Count(string(body), "data: "), "bytes are forwarded unchanged")

	require.Len(t, pipeline.post, 1, "EOF then Close runs the post-hooks once")
	final := pipeline.post[0]
	assert.True(t, final.Streamed)
	assert.Equal(t, int64(len(body)), final.BytesOut)
	require.NotNil(t, final.Usage)
	assert.Equal(t, 3, final.Usage.InputTokens)
	assert.Equal(t, 7, final.Usage.OutputTokens, "fields keep the last value reported")
	assert.InDelta(t, 0.002, final.Usage.Cost, 1e-12, "tokens are logged, not priced")
	assert.Nil(t, pipeline.postErr[0])
}

// The streaming client has no whole-response deadline, so an upstream that never answers the
// request must still be given up on by the endpoint timeout.
func TestServeStreamOpenIsBoundedByTimeout(t *testing.T) {
	released := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-released:
		}
	}))
	defer upstream.Close()
	defer close(released)
	cfg := bearerConfig("slow", upstream.URL)
	cfg.Network = &schemas.RelayNetworkConfig{TimeoutSeconds: 1}
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/events", Stream: schemas.Ptr(true)}}
	m, _ := newTestManager(t, cfg)

	begin := time.Now()
	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "slow", Method: "POST", Path: "/events", Headers: map[string]string{}})
	require.NotNil(t, bErr)
	assert.Less(t, time.Since(begin), 5*time.Second, "the wait for the headers is bounded by timeout_seconds")
	require.NotNil(t, bErr.Error.Type)
	assert.Equal(t, schemas.RequestTimedOut, *bErr.Error.Type)
	assert.Equal(t, `the upstream did not answer within 1 second; raise timeout_seconds in relay "slow"'s network settings`, bErr.Error.Message,
		"the message names the relay's own timeout, not the provider network config")
}

func TestServeStreamBilledBySizeOnEarlyClose(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte(strings.Repeat("x", 1000)))
	}))
	defer upstream.Close()
	cfg := bearerConfig("tts", upstream.URL)
	cfg.Usage = &schemas.RelayUsageConfig{UnitsMeasure: schemas.RelayUnitsBodyBytes, CostPerUnit: schemas.Ptr(0.001)}
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/tts", Stream: schemas.Ptr(true)}}
	m, pipeline := newTestManager(t, cfg)

	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "tts", Method: "POST", Path: "/tts", Headers: map[string]string{}})
	require.Nil(t, bErr)
	buf := make([]byte, 100)
	n, err := io.ReadFull(res.Stream, buf)
	require.NoError(t, err)
	require.NoError(t, res.Stream.Close())

	require.Len(t, pipeline.post, 1)
	require.NotNil(t, pipeline.post[0].Usage, "hanging up early still reports what was forwarded")
	assert.InDelta(t, float64(n)*0.001, pipeline.post[0].Usage.Cost, 1e-12)
	require.NotNil(t, pipeline.postErr[0])
}

// sseUpstream serves one small event stream for the capture tests.
func sseUpstream(t *testing.T, body string) *httptest.Server {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(upstream.Close)
	return upstream
}

// The logging plugin owns the content policy and stamps one capture decision on ctx; core/relay
// keeps no precedence of its own. Governance's or the per-request keys being present for unrelated
// reasons must not turn capture on by themselves: without the plugin's decision nothing is kept.
func TestServeStreamCaptureFollowsPluginDecision(t *testing.T) {
	const payload = "data: {\"delta\":\"a\"}\n\n"
	for _, tc := range []struct {
		name string
		set  func(ctx *schemas.BifrostContext)
		want string
	}{
		{"nothing stamped: no logging plugin, nothing captured", func(*schemas.BifrostContext) {}, ""},
		{"plugin asked for capture", func(ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeyRelayContentCapture, true)
		}, payload},
		{"plugin declined capture", func(ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeyRelayContentCapture, false)
		}, ""},
		{"governance alone does not turn capture on", func(ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeyGovernanceDisableContentLogging, false)
			ctx.SetValue(schemas.BifrostContextKeyAllowPerRequestStorageOverride, true)
			ctx.SetValue(schemas.BifrostContextKeyDisableContentLogging, false)
		}, ""},
		{"governance alone does not turn capture off", func(ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeyRelayContentCapture, true)
			ctx.SetValue(schemas.BifrostContextKeyGovernanceDisableContentLogging, true)
		}, payload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := sseUpstream(t, payload)
			cfg := bearerConfig("llm", upstream.URL)
			cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/chat", Stream: schemas.Ptr(true)}}
			m, pipeline := newTestManager(t, cfg)
			ctx := testCtx(t)
			tc.set(ctx)
			res, bErr := m.Serve(ctx, Request{Endpoint: "llm", Method: "POST", Path: "/chat", Headers: map[string]string{}})
			require.Nil(t, bErr)
			body, err := io.ReadAll(res.Stream)
			require.NoError(t, err)
			require.NoError(t, res.Stream.Close())
			require.Len(t, pipeline.post, 1)
			assert.Equal(t, tc.want, string(pipeline.post[0].Body))
			if tc.want != "" {
				assert.Equal(t, body, pipeline.post[0].Body, "the capture matches what was forwarded")
			}
		})
	}
}

// A streamed reply's body reaches the post-hooks in full, as a buffered reply's does and as the
// stream accumulator keeps an LLM stream: there is no bound of the relay's own on the capture.
func TestServeStreamCapturesWholeReply(t *testing.T) {
	body := strings.Repeat("data: {\"chunk\":\"xxxxxxxx\"}\n\n", 160*1024) // ~4.7 MiB
	upstream := sseUpstream(t, body)
	cfg := bearerConfig("llm", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/chat", Stream: schemas.Ptr(true)}}
	m, pipeline := newTestManager(t, cfg)

	ctx := testCtx(t)
	ctx.SetValue(schemas.BifrostContextKeyRelayContentCapture, true)
	res, bErr := m.Serve(ctx, Request{Endpoint: "llm", Method: "POST", Path: "/chat", Headers: map[string]string{}})
	require.Nil(t, bErr)
	_, err := io.ReadAll(res.Stream)
	require.NoError(t, err)
	require.NoError(t, res.Stream.Close())

	require.Len(t, pipeline.post, 1)
	require.Equal(t, len(body), len(pipeline.post[0].Body), "the whole streamed reply is captured")
	assert.True(t, string(pipeline.post[0].Body) == body, "the captured bytes are the reply's bytes")
}

// pastFormerCap is just over the 64 MiB the relay once refused a buffered reply above and cut a
// streamed capture at, so the size tests fail against that bound and pass without it.
const pastFormerCap = 64<<20 + 1<<20

// sizedUpstream serves size bytes in 1 MiB writes, so the test never holds the reply as one string.
func sizedUpstream(t *testing.T, contentType string, size int) *httptest.Server {
	t.Helper()
	chunk := []byte(strings.Repeat("x", 1<<20))
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		for sent := 0; sent < size; sent += len(chunk) {
			if _, err := w.Write(chunk[:min(len(chunk), size-sent)]); err != nil {
				return
			}
		}
	}))
	t.Cleanup(upstream.Close)
	return upstream
}

// A buffered reply has no size bound of the relay's own, as a provider's unary reply has none: a
// large JSON or binary reply on a route that does not stream is relayed whole, never refused.
func TestServeBufferedRelaysLargeReplyWhole(t *testing.T) {
	upstream := sizedUpstream(t, "application/octet-stream", pastFormerCap)
	cfg := bearerConfig("files", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "GET", Path: "/download", Stream: schemas.Ptr(false)}}
	m, pipeline := newTestManager(t, cfg)

	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "files", Method: "GET", Path: "/download", Headers: map[string]string{}})
	require.Nil(t, bErr, "a large buffered reply is not refused for its size")
	require.NotNil(t, res.Response)
	assert.Equal(t, http.StatusOK, res.Response.StatusCode)
	assert.Equal(t, pastFormerCap, len(res.Response.Body))
	require.Len(t, pipeline.post, 1)
	assert.Equal(t, int64(pastFormerCap), pipeline.post[0].BytesOut)
}

// A streamed reply is captured whole for the log row past any former bound, as the stream
// accumulator keeps an LLM stream.
func TestServeStreamCapturesPastFormerCap(t *testing.T) {
	upstream := sizedUpstream(t, "application/octet-stream", pastFormerCap)
	cfg := bearerConfig("files", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "GET", Path: "/download", Stream: schemas.Ptr(true)}}
	m, pipeline := newTestManager(t, cfg)

	ctx := testCtx(t)
	ctx.SetValue(schemas.BifrostContextKeyRelayContentCapture, true)
	res, bErr := m.Serve(ctx, Request{Endpoint: "files", Method: "GET", Path: "/download", Headers: map[string]string{}})
	require.Nil(t, bErr)
	_, err := io.Copy(io.Discard, res.Stream)
	require.NoError(t, err)
	require.NoError(t, res.Stream.Close())
	require.Len(t, pipeline.post, 1)
	assert.Equal(t, pastFormerCap, len(pipeline.post[0].Body), "the capture is not cut at a size of the relay's own")
}

// Every forwarded chunk touches the logging plugin's activity slot, so a live stream is never
// reaped as stale, the way PostLLMHook refreshes LastActivity per chunk.
func TestServeStreamTouchesActivityPerChunk(t *testing.T) {
	upstream := sseUpstream(t, "data: {\"delta\":\"a\"}\n\n")
	cfg := bearerConfig("llm", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/chat", Stream: schemas.Ptr(true)}}
	m, _ := newTestManager(t, cfg)

	var activity atomic.Int64
	seed := time.Now().Add(-time.Hour).UnixNano()
	activity.Store(seed)
	ctx := testCtx(t)
	ctx.SetValue(schemas.BifrostContextKeyRelayActivity, &activity)
	res, bErr := m.Serve(ctx, Request{Endpoint: "llm", Method: "POST", Path: "/chat", Headers: map[string]string{}})
	require.Nil(t, bErr)
	_, err := io.ReadAll(res.Stream)
	require.NoError(t, err)
	require.NoError(t, res.Stream.Close())
	assert.Greater(t, activity.Load(), seed, "a forwarded chunk refreshes the activity slot")
}

// A stream that goes quiet past stream_idle_timeout_in_seconds ends as a timeout, the type the
// LLM path gives the same stall, not as a generic transport error.
func TestServeStreamIdleTimeoutIsATimeout(t *testing.T) {
	released := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"delta\":\"a\"}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-released:
		}
	}))
	defer upstream.Close()
	defer close(released)
	cfg := bearerConfig("slow", upstream.URL)
	cfg.Network = &schemas.RelayNetworkConfig{StreamIdleTimeoutInSeconds: 1}
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/events", Stream: schemas.Ptr(true)}}
	m, pipeline := newTestManager(t, cfg)

	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "slow", Method: "POST", Path: "/events", Headers: map[string]string{}})
	require.Nil(t, bErr)
	_, err := io.ReadAll(res.Stream)
	require.Error(t, err, "the idle guard ends the stream")
	require.NoError(t, res.Stream.Close())

	require.Len(t, pipeline.postErr, 1)
	require.NotNil(t, pipeline.postErr[0])
	require.NotNil(t, pipeline.postErr[0].Error.Type)
	assert.Equal(t, schemas.RequestTimedOut, *pipeline.postErr[0].Error.Type)
	assert.Equal(t, `the upstream sent nothing for 1 second; raise stream_idle_timeout_in_seconds in relay "slow"'s network settings`, pipeline.postErr[0].Error.Message)
}

func TestServeJobRouteHandsBackJob(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/jobs/j-1" {
			_, _ = io.WriteString(w, `{"status":"SUCCEEDED","pages":3}`)
			return
		}
		_, _ = io.WriteString(w, `{"JobId":"j-1"}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("textract", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{
		Method: "POST", Path: "/start",
		Usage: &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.01)},
		Job: &schemas.RelayJobConfig{
			IDPath: "JobId", StatusPath: "status", Succeeded: []string{"SUCCEEDED"},
			Poll:  schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"},
			Usage: &schemas.RelayUsageConfig{UnitsPath: "pages", CostPerUnit: schemas.Ptr(0.05)},
		},
	}}
	m, _ := newTestManager(t, cfg)

	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "textract", Method: "POST", Path: "/start", Headers: map[string]string{}})
	require.Nil(t, bErr)
	require.NotNil(t, res.Response.Usage)
	assert.InDelta(t, 0.01, res.Response.Usage.Cost, 1e-12, "the start call carries the route fee")
	job := res.Response.Usage.Job
	require.NotNil(t, job)
	assert.Equal(t, "j-1", job.ID)

	snap, err := ParseJobSnapshot(job.Params)
	require.NoError(t, err)
	poll, bErr := m.PollJob(testCtx(t), "textract", snap.PollRequest(job.ID))
	require.Nil(t, bErr, "a poll skips the route check")
	status := snap.Status(poll.Body)
	done, succeeded := snap.Outcome(status)
	assert.True(t, done && succeeded)
	priced, ok := snap.Price(poll.ContentType, poll.Body)
	require.True(t, ok)
	assert.InDelta(t, 3*0.05, priced.Cost, 1e-12, "the route fee was charged on the start call, not again at settlement")
	assert.Nil(t, res.Response.JobStatusCheck, "a start call is not a status check")

	// A caller's own status check names its job, so the logging plugin can settle it from the reply.
	cfg.Routes = append(cfg.Routes, schemas.RelayRouteConfig{Method: "GET", Path: "/jobs/**"})
	m, _ = newTestManager(t, cfg)
	res, bErr = m.Serve(testCtx(t), Request{Endpoint: "textract", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}})
	require.Nil(t, bErr)
	require.NotNil(t, res.Response.JobStatusCheck)
	assert.Equal(t, "j-1", res.Response.JobStatusCheck.JobID)
	assert.Equal(t, "application/json", res.Response.JobStatusCheck.ContentType)
	assert.Nil(t, res.Response.Usage, "the status check itself stays free")
}

// A caller's status check is relayed free with no route of its own, on a charged catch-all too,
// while a disabled route still refuses it and other calls keep their route's price.
func TestServeRelaysStatusChecksFree(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	relayWith := func(routes ...schemas.RelayRouteConfig) *Manager {
		cfg := bearerConfig("jobs", upstream.URL)
		cfg.Routes = append([]schemas.RelayRouteConfig{{
			Method: "POST", Path: "/start",
			Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}},
		}}, routes...)
		m, _ := newTestManager(t, cfg)
		return m
	}
	get := func(m *Manager, path string) (*Result, *schemas.BifrostError) {
		return m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: path, Headers: map[string]string{}})
	}

	m := relayWith()
	res, bErr := get(m, "/jobs/j-1")
	require.Nil(t, bErr, "a status check needs no route")
	assert.Nil(t, res.Response.Usage)
	require.NotNil(t, res.Response.JobStatusCheck)
	assert.Equal(t, "j-1", res.Response.JobStatusCheck.JobID)
	require.Len(t, res.Response.JobStatusCheck.Matches, 1, "the matched template goes to settlement")
	assert.Equal(t, "/jobs/{{job.id}}", res.Response.JobStatusCheck.Matches[0].Poll.Path)
	assert.NotEmpty(t, res.Response.JobStatusCheck.Matches[0].RouteKey)
	_, bErr = get(m, "/other")
	require.NotNil(t, bErr, "any other unrouted call is still refused")
	assert.Equal(t, http.StatusNotFound, *bErr.StatusCode)
	_, bErr = get(m, "/jobs/../admin")
	require.NotNil(t, bErr, "a dot segment never passes as a status check")

	m = relayWith(schemas.RelayRouteConfig{Method: "GET", Path: "/**", Billable: schemas.Ptr(true), Usage: &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.5)}})
	res, bErr = get(m, "/jobs/j-1")
	require.Nil(t, bErr)
	assert.Nil(t, res.Response.Usage, "a status check on a charged catch-all is free")
	res, bErr = get(m, "/other")
	require.Nil(t, bErr)
	require.NotNil(t, res.Response.Usage)
	assert.InDelta(t, 0.5, res.Response.Usage.Cost, 1e-12, "other calls keep the route's price")

	m = relayWith(schemas.RelayRouteConfig{Method: "GET", Path: "/jobs/**", Enabled: schemas.Ptr(false)})
	_, bErr = get(m, "/jobs/j-1")
	require.NotNil(t, bErr, "a disabled route still refuses status checks")
	assert.Equal(t, http.StatusNotFound, *bErr.StatusCode)
}

// A call that matches two jobs' templates for one id carries both, so settlement can accept it for
// a job started under either.
func TestServeStatusCheckCarriesEveryMatchingTemplate(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"DONE"}`)
	}))
	defer upstream.Close()
	job := func(header string) *schemas.RelayJobConfig {
		return &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"},
			Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}", Headers: map[string]string{header: "1"}}}
	}
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/a", Job: job("X-A")}, {Method: "POST", Path: "/b", Job: job("X-B")}}
	m, _ := newTestManager(t, cfg)
	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{"x-a": "1", "x-b": "1"}})
	require.Nil(t, bErr)
	require.NotNil(t, res.Response.JobStatusCheck)
	assert.Len(t, res.Response.JobStatusCheck.Matches, 2)
}

// Only a job Bifrost started makes a call a free status check: an id the template merely fits (a
// deeper path read as an id with slashes) follows the routes.
func TestServeStatusCheckNeedsAStartedJob(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/jobs", Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}}},
		{Method: "GET", Path: "/jobs/*/result", Billable: schemas.Ptr(true), Usage: &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.5)}},
	}
	m, _ := newTestManager(t, cfg)
	var asked []string
	m.SetJobLookup(func(_ context.Context, relayName, routeKey, jobID string) (bool, error) {
		asked = append(asked, relayName+"|"+jobID)
		return jobID == "j-1" && routeKey != "", nil
	})
	get := func(path string) (*Result, *schemas.BifrostError) {
		return m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: path, Headers: map[string]string{}})
	}
	res, bErr := get("/jobs/j-1")
	require.Nil(t, bErr)
	assert.Nil(t, res.Response.Usage, "the started job's status check is free")
	require.NotNil(t, res.Response.JobStatusCheck)

	res, bErr = get("/jobs/j-1/result")
	require.Nil(t, bErr)
	require.NotNil(t, res.Response.Usage, "j-1/result is no job Bifrost started, so the route's price applies")
	assert.InDelta(t, 0.5, res.Response.Usage.Cost, 1e-12)
	assert.Nil(t, res.Response.JobStatusCheck)

	_, bErr = get("/jobs/j-1/anything/deep")
	require.NotNil(t, bErr, "a path no route allows stays refused")
	assert.Equal(t, http.StatusNotFound, *bErr.StatusCode)
	assert.Contains(t, asked, "jobs|j-1/anything/deep")

	m.SetJobLookup(nil)
	_, bErr = get("/jobs/j-1")
	require.NotNil(t, bErr, "with no job store nothing is a status check")
}

// A pre-hook that rewrites a call onto a disabled route gets that route's 404, even when the
// rewritten call is another job's status check.
func TestServeRewriteOntoADisabledRouteIsRefused(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	job := func(path string) *schemas.RelayJobConfig {
		return &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: path}}
	}
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/v1/start", Job: job("/v1/jobs/{{job.id}}")},
		{Method: "POST", Path: "/v2/start", Job: job("/v2/jobs/{{job.id}}")},
		{Method: "GET", Path: "/v2/jobs/*", Enabled: schemas.Ptr(false)},
	}
	m, pipeline := newTestManager(t, cfg)
	pipeline.rewrite = func(req *schemas.BifrostRelayRequest) { req.Path = "/v2/jobs/j-2" }
	rec := newSpanRecorder()
	_, bErr := m.Serve(tracedCtx(t, rec), Request{Endpoint: "jobs", Method: "GET", Path: "/v1/jobs/j-1", Headers: map[string]string{}})
	require.NotNil(t, bErr)
	assert.Equal(t, http.StatusNotFound, *bErr.StatusCode)
	rec.mu.Lock()
	_, ended := rec.status["relay.jobs"]
	rec.mu.Unlock()
	assert.True(t, ended, "the refusal is counted in relay metrics, as a short-circuit is")
	assert.Zero(t, hits.Load(), "nothing reached the upstream")
}

// The recheck after the pre-hooks sees the caller's x-bf-eh-* headers as the first check does, so a
// call that picked an enabled route through one is not sent to a disabled one with no plugin involved.
func TestServeRecheckSeesCallerExtraHeaders(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[]}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("items", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "GET", Path: "/items", Headers: map[string]string{"X-Mode": "allowed"}},
		{Method: "GET", Path: "/items", Enabled: schemas.Ptr(false)},
	}
	m, _ := newTestManager(t, cfg)
	ctx := testCtx(t)
	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{"x-mode": {"allowed"}})
	_, bErr := m.Serve(ctx, Request{Endpoint: "items", Method: "GET", Path: "/items", Headers: map[string]string{}})
	require.Nil(t, bErr)
	assert.Equal(t, int32(1), hits.Load(), "the enabled route the caller's header picked serves it")
}

// A header added by a pre-hook can select a disabled route as well as a rewritten path can.
func TestServeHeaderOnlyRewriteOntoADisabledRouteIsRefused(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/start", Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}}},
		{Method: "GET", Path: "/jobs/*", Headers: map[string]string{"X-Admin": "1"}, Enabled: schemas.Ptr(false)},
	}
	m, pipeline := newTestManager(t, cfg)
	pipeline.rewrite = func(req *schemas.BifrostRelayRequest) { req.Headers["X-Admin"] = "1" }
	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}})
	require.NotNil(t, bErr)
	assert.Equal(t, http.StatusNotFound, *bErr.StatusCode)
	assert.Zero(t, hits.Load(), "nothing reached the upstream")
}

// A status check a pre-hook rewrites onto an ordinary route is refused: it was admitted and logged as
// a free status check, so it is never sent as another, priced call.
func TestServeRewrittenStatusCheckOntoARouteIsRefused(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/start", Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}}},
		{Method: "GET", Path: "/search", Billable: schemas.Ptr(true)},
	}
	m, pipeline := newTestManager(t, cfg)
	pipeline.rewrite = func(req *schemas.BifrostRelayRequest) { req.Path = "/search" }
	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}})
	require.NotNil(t, bErr)
	assert.Equal(t, http.StatusNotFound, *bErr.StatusCode)
	assert.Zero(t, hits.Load(), "nothing reached the upstream")
}

// A billable start a pre-hook turns into a known status check keeps the price decided on arrival, and
// its reply never registers another job.
func TestServeStartRewrittenIntoAStatusCheckRegistersNoJob(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"j-2","status":"RUNNING"}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/start", Usage: &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.01)},
		Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}}}}
	m, pipeline := newTestManager(t, cfg)
	pipeline.rewrite = func(req *schemas.BifrostRelayRequest) { req.Method, req.Path, req.Body = "GET", "/jobs/j-1", nil }
	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "POST", Path: "/start", Headers: map[string]string{}, Body: []byte(`{}`)})
	require.Nil(t, bErr)
	require.NotNil(t, res.Response)
	require.NotNil(t, res.Response.Usage, "priced as the start it arrived as")
	require.NotNil(t, res.Response.JobStatusCheck, "and recognised as the status check it became")
	assert.Nil(t, res.Response.Usage.Job, "its reply does not register another job")
}

// A status check whose job cannot be looked up (the store failed) is neither free nor priced: it is
// refused with a retryable 503 and never sent.
func TestServeStatusCheckWithAFailedLookupIsRetried(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/start", Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}}},
		{Method: "GET", Path: "/**", Usage: &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.5)}},
	}
	m, _ := newTestManager(t, cfg)
	m.SetJobLookup(func(context.Context, string, string, string) (bool, error) {
		return false, errors.New("store unavailable")
	})
	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}})
	require.NotNil(t, bErr)
	assert.Equal(t, http.StatusServiceUnavailable, *bErr.StatusCode)
	assert.Zero(t, hits.Load(), "not charged at the catch-all's price, and not sent")
}

// A body the route's forced fields create is sent as JSON, so the status check test sees it as JSON
// too: a body-less call that arrived as text/plain is still recognised and relayed free.
func TestServeCreatedBodyIsTestedAsJSON(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/start", Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"},
			Poll: schemas.RelayJobPoll{Method: "POST", Path: "/status", Body: `{"Id":"{{job.id}}"}`}}},
		{Method: "POST", Path: "/status", Usage: &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.5)},
			BodyOverrides: map[string]json.RawMessage{"Id": json.RawMessage(`"j1"`)}},
	}
	m, _ := newTestManager(t, cfg)
	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "POST", Path: "/status", Headers: map[string]string{"Content-Type": "text/plain"}})
	require.Nil(t, bErr)
	require.NotNil(t, res.Response.JobStatusCheck, "recognised as a status check")
	assert.Nil(t, res.Response.Usage, "and relayed free, not at the route's price")
}

// A pre-hook that rewrites an unrouted status check into something that no longer matches a job
// gets the 404 an unrouted call gets, instead of being forwarded free.
func TestServeRewrittenStatusCheckFallsBackToTheRoutes(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/start",
		Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}}}}
	m, pipeline := newTestManager(t, cfg)
	pipeline.rewrite = func(req *schemas.BifrostRelayRequest) { req.Path = "/admin/export" }
	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}})
	require.NotNil(t, bErr)
	assert.Equal(t, http.StatusNotFound, *bErr.StatusCode)
	assert.Zero(t, hits.Load(), "nothing reached the upstream")
}

// Templates can read one call differently: /jobs/accounts/j1 is job accounts/j1 to /jobs/{{job.id}}
// and job j1 to /jobs/accounts/{{job.id}}. The more specific template is tried first, and each
// reading is checked against the jobs the relay started, so the real job is found.
func TestServeStatusCheckTriesTheMostSpecificTemplateFirst(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	job := func(path string) *schemas.RelayJobConfig {
		return &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: path}}
	}
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/jobs", Job: job("/jobs/{{job.id}}")},
		{Method: "POST", Path: "/accounts", Job: job("/jobs/accounts/{{job.id}}")},
	}
	m, _ := newTestManager(t, cfg)
	var asked []string
	m.SetJobLookup(func(_ context.Context, _, _, jobID string) (bool, error) {
		asked = append(asked, jobID)
		return jobID == "j1", nil
	})
	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/accounts/j1", Headers: map[string]string{}})
	require.Nil(t, bErr)
	require.NotNil(t, res.Response.JobStatusCheck)
	assert.Equal(t, "j1", res.Response.JobStatusCheck.JobID)
	require.NotEmpty(t, asked)
	assert.Equal(t, "j1", asked[0], "the more specific template is asked first")
}

// A pre-hook that rewrites a status check in place is matched again, so the reply is recorded
// against the job the upstream was actually asked about.
func TestServeMatchesTheStatusCheckThatIsSent(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"DONE"}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{
		Method: "POST", Path: "/start",
		Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}},
	}}
	m, pipeline := newTestManager(t, cfg)
	pipeline.rewrite = func(req *schemas.BifrostRelayRequest) { req.Path = "/jobs/j-2" }
	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}})
	require.Nil(t, bErr)
	require.NotNil(t, res.Response.JobStatusCheck)
	assert.Equal(t, "j-2", res.Response.JobStatusCheck.JobID)
}

// A status check that reaches the job route itself (a stored relay loaded with a warning) never
// starts a job, even when its reply carries an id at the job's id path.
func TestServeStatusCheckStartsNoJob(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"JobId":"j-1","JobStatus":"IN_PROGRESS"}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("textract", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{
		Method: "POST", Path: "/",
		Job: &schemas.RelayJobConfig{IDPath: "JobId", StatusPath: "JobStatus", Succeeded: []string{"SUCCEEDED"},
			Poll: schemas.RelayJobPoll{Path: "/", Body: `{"JobId":"{{job.id}}"}`}},
	}}
	m := NewManager(nil, nil)
	m.SetPluginPipeline(func() PluginPipeline { return &fakePipeline{} }, func(PluginPipeline) {})
	m.SetJobLookup(func(context.Context, string, string, string) (bool, error) { return true, nil })
	require.NoError(t, m.Replace([]*schemas.RelayConfig{cfg}))
	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "textract", Method: "POST", Path: "/", Headers: map[string]string{"content-type": "application/json"}, Body: []byte(`{"JobId":"j-1"}`)})
	require.Nil(t, bErr)
	require.NotNil(t, res.Response.JobStatusCheck)
	if res.Response.Usage != nil {
		assert.Nil(t, res.Response.Usage.Job, "a status check starts no job")
	}
}

// Status check matching runs on a 2xx reply of a relay with an async job; other relays skip it.
func BenchmarkServeStatusCheckMatching(b *testing.B) {
	// Built as a live relay is, so the job routes are ranked (jobOrder) and every template is visited.
	cfg := bearerConfig("jobs", "https://jobs.example.com")
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/start", Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"},
		Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}}}}
	e, err := newEndpoint(cfg, nil)
	require.NoError(b, err)
	req := &schemas.BifrostRelayRequest{Method: "GET", Path: "/jobs/j-1"}
	require.Equal(b, "j-1", e.statusCheckJobID(context.Background(), req), "the template matches before it is timed")
	b.ReportAllocs()
	for b.Loop() {
		_ = e.statusCheckJobID(context.Background(), req)
	}
}

// The cost every other call on a job relay pays: the templates are tried and none fits.
// The extra lookup a relay with a disabled route does after the pre-hooks: one route selection.
func BenchmarkServeDisabledRouteRecheck(b *testing.B) {
	cfg := bearerConfig("api", "https://api.example.com")
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "GET", Path: "/admin/**", Enabled: schemas.Ptr(false)},
		{Method: "POST", Path: "/", Headers: map[string]string{"X-Amz-Target": "Textract.Start*"}},
		{Method: "POST", Path: "/", Headers: map[string]string{"X-Amz-Target": "Textract.Get*"}},
		{Method: "GET", Path: "/v1/jobs/*"},
		{Method: "GET", Path: "/v1/**"},
	}
	e, err := newEndpoint(cfg, nil)
	require.NoError(b, err)
	require.True(b, e.hasDisabled)
	headers := map[string]string{"X-Amz-Target": "Textract.GetDocumentAnalysis"}
	b.ReportAllocs()
	for b.Loop() {
		_ = e.selectRoute("POST", "/", headers)
	}
}

func BenchmarkServeStatusCheckMatchingNoMatch(b *testing.B) {
	cfg := bearerConfig("jobs", "https://jobs.example.com")
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/start", Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"},
		Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}}}}
	e, err := newEndpoint(cfg, nil)
	require.NoError(b, err)
	req := &schemas.BifrostRelayRequest{Method: "POST", Path: "/search"}
	require.Empty(b, e.statusCheckJobID(context.Background(), req))
	b.ReportAllocs()
	for b.Loop() {
		_ = e.statusCheckJobID(context.Background(), req)
	}
}

func TestServeRequestSideBillingRefusesAmbiguousBody(t *testing.T) {
	cfg := bearerConfig("translate", "https://example.com")
	cfg.SkipRouteCheck = true
	cfg.Usage = &schemas.RelayUsageConfig{UnitsSource: schemas.RelayUnitsFromRequest, UnitsPath: "Text", UnitsMeasure: schemas.RelayUnitsChars, CostPerUnit: schemas.Ptr(0.000015)}
	m, pipeline := newTestManager(t, cfg)
	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "translate", Method: "POST", Path: "/", Headers: map[string]string{}, Body: []byte(`{"Text":"a","text":"bbbb"}`)})
	require.NotNil(t, bErr)
	assert.Equal(t, http.StatusBadRequest, *bErr.StatusCode)
	assert.Empty(t, pipeline.pre)
}

func TestServeForcesBodyOverrides(t *testing.T) {
	var gotBody, gotContentType string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody, gotContentType = string(body), r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"usage":{"credits":2}}`)
	}))
	defer upstream.Close()

	cfg := bearerConfig("tavily", upstream.URL)
	cfg.SkipRouteCheck = true
	cfg.Usage = &schemas.RelayUsageConfig{ModelPath: "model", UnitsPath: "usage.credits", CostPerUnit: schemas.Ptr(0.008)}
	cfg.BodyOverrides = map[string]json.RawMessage{"include_usage": json.RawMessage("true"), "model": json.RawMessage(`"tavily-basic"`)}
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/search", BodyOverrides: map[string]json.RawMessage{"model": json.RawMessage(`"tavily-advanced"`), "search_depth": json.RawMessage(`"advanced"`)}},
		{Method: "POST", Path: "/translate", Usage: &schemas.RelayUsageConfig{UnitsSource: schemas.RelayUnitsFromRequest, UnitsMeasure: schemas.RelayUnitsBodyBytes, CostPerUnit: schemas.Ptr(0.001)}},
		{Method: "GET", Path: "/usage"},
	}
	m, pipeline := newTestManager(t, cfg)
	serve := func(method, path string, headers map[string]string, body string) (*Result, *schemas.BifrostError) {
		return m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: method, Path: path, Headers: headers, Body: []byte(body)})
	}
	jsonHeaders := map[string]string{"content-type": "application/json"}

	res, bErr := serve("POST", "/search", jsonHeaders, `{"query":"x","include_usage":false,"model":"mine"}`)
	require.Nil(t, bErr)
	assert.JSONEq(t, `{"query":"x","include_usage":true,"model":"tavily-advanced","search_depth":"advanced"}`, gotBody, "the route's fields apply over the relay's, and the caller's values are replaced")
	assert.InDelta(t, 2*0.008, res.Response.Usage.Cost, 1e-12)
	require.Len(t, pipeline.pre, 1)
	assert.JSONEq(t, gotBody, string(pipeline.pre[0].Body), "the hooks (and the log row) see the body that is sent")
	assert.Equal(t, "tavily-advanced", pipeline.pre[0].Model, "the model is read from the body that is sent")

	_, bErr = serve("POST", "/crawl", map[string]string{}, ``)
	require.Nil(t, bErr, "a call matching no route takes the relay's fields")
	assert.JSONEq(t, `{"include_usage":true,"model":"tavily-basic"}`, gotBody)
	assert.Equal(t, "application/json", gotContentType, "a created body is labelled JSON")
	_, bErr = serve("POST", "/crawl", map[string]string{"content-type": "application/x-amz-json-1.1"}, ``)
	require.Nil(t, bErr)
	assert.Equal(t, "application/x-amz-json-1.1", gotContentType, "a JSON content type already set is kept")

	_, bErr = serve("POST", "/translate", jsonHeaders, `{"q":"hello"}`)
	require.Nil(t, bErr)
	sent := gotBody
	require.Len(t, pipeline.post, 4)
	require.NotNil(t, pipeline.post[3].Usage)
	assert.InDelta(t, float64(len(sent))*0.001, pipeline.post[3].Usage.Cost, 1e-12, "a request-side quantity is measured on the body that is sent")

	_, bErr = serve("GET", "/usage", map[string]string{}, ``)
	require.Nil(t, bErr)
	assert.Empty(t, gotBody, "an empty GET gets no body")

	for name, tc := range map[string]struct {
		headers map[string]string
		body    string
		want    string
	}{
		"duplicate key": {jsonHeaders, `{"include_usage":false,"include_usage":false}`, "more than once"},
		"case variant":  {jsonHeaders, `{"Include_Usage":false}`, "different letter case"},
		"not JSON":      {map[string]string{"content-type": "text/plain"}, `query=x`, "must be a JSON object"},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(pipeline.pre)
			_, bErr := serve("POST", "/search", tc.headers, tc.body)
			require.NotNil(t, bErr)
			assert.Equal(t, http.StatusBadRequest, *bErr.StatusCode)
			assert.Contains(t, bErr.Error.Message, tc.want)
			assert.Len(t, pipeline.pre, before, "a refused body reaches no hook and no upstream")
		})
	}
}

// usageGatedUpstream answers like Tavily: usage.credits is reported only when the request carries
// "include_usage": true. It records each body it received.
func usageGatedUpstream(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if providerUtils.GetJSONField(raw, "include_usage").Raw == "true" {
			_, _ = io.WriteString(w, `{"results":[],"usage":{"credits":3}}`)
			return
		}
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), bodies...) }
}

// A relay-level include_usage is what makes a caller's call billable at all, whatever the caller sent.
func TestServeRelayBodyOverridePricesCallersThatOmitTheField(t *testing.T) {
	upstream, bodies := usageGatedUpstream(t)
	cfg := bearerConfig("tavily", upstream.URL)
	cfg.SkipRouteCheck = true
	cfg.Usage = &schemas.RelayUsageConfig{UnitsPath: "usage.credits", CostPerUnit: schemas.Ptr(0.008)}
	cfg.BodyOverrides = map[string]json.RawMessage{"include_usage": json.RawMessage("true")}
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/search"},
		{Method: "POST", Path: "/off", BodyOverrides: map[string]json.RawMessage{"include_usage": json.RawMessage("false")}},
		{Method: "POST", Path: "/raw", InheritBodyOverrides: schemas.Ptr(false)},
	}
	m, _ := newTestManager(t, cfg)
	jsonHeaders := map[string]string{"content-type": "application/json"}

	for name, tc := range map[string]struct{ path, body string }{
		"caller omits it":       {"/search", `{"query":"x"}`},
		"caller turns it off":   {"/search", `{"query":"x","include_usage":false}`},
		"caller already set it": {"/search", `{"query":"x","include_usage":true}`},
		"caller sends nothing":  {"/search", ``},
		"unlisted path":         {"/crawl", `{"url":"https://example.com"}`},
	} {
		t.Run(name, func(t *testing.T) {
			res, bErr := m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: "POST", Path: tc.path, Headers: jsonHeaders, Body: []byte(tc.body)})
			require.Nil(t, bErr)
			sent := bodies()
			assert.Equal(t, "true", providerUtils.GetJSONField([]byte(sent[len(sent)-1]), "include_usage").Raw)
			require.NotNil(t, res.Response.Usage)
			assert.InDelta(t, 3*0.008, res.Response.Usage.Cost, 1e-12, "every call is priced from the credits the forced field asks for")
		})
	}

	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: "POST", Path: "/raw", Headers: jsonHeaders, Body: []byte(`{"query":"x","include_usage":false}`)})
	require.Nil(t, bErr)
	sent := bodies()
	assert.Equal(t, `{"query":"x","include_usage":false}`, sent[len(sent)-1], "a route that turns the relay's fields off forwards the caller's body as sent")
	assert.InDelta(t, 0, res.Response.Usage.Cost, 1e-12)

	res, bErr = m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: "POST", Path: "/off", Headers: jsonHeaders, Body: []byte(`{"query":"x","include_usage":true}`)})
	require.Nil(t, bErr)
	sent = bodies()
	assert.Equal(t, "false", providerUtils.GetJSONField([]byte(sent[len(sent)-1]), "include_usage").Raw, "a route's value replaces the relay's")
	assert.InDelta(t, 0, res.Response.Usage.Cost, 1e-12)
}

// Relays and routes without body_overrides forward the caller's bytes as before, whatever they are.
func TestServeWithoutBodyOverridesForwardsTheBodyUnchanged(t *testing.T) {
	var got []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer upstream.Close()
	plain := bearerConfig("plain", upstream.URL)
	plain.SkipRouteCheck = true
	mixed := bearerConfig("mixed", upstream.URL)
	mixed.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/forced", BodyOverrides: map[string]json.RawMessage{"include_usage": json.RawMessage("true")}},
		{Method: "POST", Path: "/raw"},
	}
	m := NewManager(nil, nil)
	require.NoError(t, m.Upsert(plain))
	require.NoError(t, m.Upsert(mixed))

	for _, body := range []string{
		`query=x`,
		`{"include_usage":false,"include_usage":false}`,
		`{"Include_Usage":false}`,
		`[1,2]`,
		"{\n  \"query\" : \"x\"\n}",
		``,
	} {
		for _, target := range []struct{ relay, path string }{{"plain", "/anything"}, {"mixed", "/raw"}} {
			_, bErr := m.Serve(testCtx(t), Request{Endpoint: target.relay, Method: "POST", Path: target.path, Headers: map[string]string{}, Body: []byte(body)})
			require.Nil(t, bErr, "%s %q", target.relay, body)
			assert.Equal(t, body, string(got), "%s %s forwards the bytes as sent", target.relay, target.path)
		}
	}
}

// SigV4 signs the body that is sent, so the forced fields are covered by the signature.
func TestServeSignsTheForcedBody(t *testing.T) {
	var gotBody []byte
	var gotHash, gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotHash, gotAuth = r.Header.Get("X-Amz-Content-Sha256"), r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		_, _ = io.WriteString(w, `{"JobId":"j-1"}`)
	}))
	defer upstream.Close()
	cfg := &schemas.RelayConfig{
		Name: "textract", BaseURL: upstream.URL,
		Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthAWSSigV4, AWS: &schemas.RelayAWSAuthConfig{Service: "textract"}},
		Credential: &schemas.RelayCredential{AWS: &schemas.RelayAWSCredential{
			AccessKey: schemas.NewSecretVar("AKIDEXAMPLE"), SecretKey: schemas.NewSecretVar("secret"), Region: schemas.NewSecretVar("us-east-1"),
		}},
		BodyOverrides: map[string]json.RawMessage{"OutputConfig": json.RawMessage(`{"S3Bucket":"audit"}`)},
		Routes:        []schemas.RelayRouteConfig{{Method: "POST", Path: "/", Headers: map[string]string{"X-Amz-Target": "Textract.Start*"}}},
	}
	m, _ := newTestManager(t, cfg)
	headers := map[string]string{"x-amz-target": "Textract.StartDocumentAnalysis", "content-type": "application/x-amz-json-1.1"}
	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "textract", Method: "POST", Path: "/", Headers: headers, Body: []byte(`{"DocumentLocation":{}}`)})
	require.Nil(t, bErr)
	assert.JSONEq(t, `{"DocumentLocation":{},"OutputConfig":{"S3Bucket":"audit"}}`, string(gotBody))
	sum := sha256.Sum256(gotBody)
	assert.Equal(t, hex.EncodeToString(sum[:]), gotHash, "the signed payload hash is the sent body's")
	assert.Contains(t, gotAuth, "AWS4-HMAC-SHA256")
}

// A streamed route and a job's start call get the forced fields like any buffered call.
func TestServeForcesBodyOnStreamAndJobRoutes(t *testing.T) {
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/stream" {
			gotBody = string(raw)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"usage\":{\"credits\":2}}\n\n")
			return
		}
		if r.URL.Path == "/start" {
			gotBody = string(raw)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"JobId":"j-1"}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("svc", upstream.URL)
	cfg.Usage = &schemas.RelayUsageConfig{UnitsPath: "usage.credits", CostPerUnit: schemas.Ptr(0.01)}
	cfg.BodyOverrides = map[string]json.RawMessage{"include_usage": json.RawMessage("true")}
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/stream", Stream: schemas.Ptr(true)},
		{Method: "POST", Path: "/start", Usage: &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.01)}, Job: &schemas.RelayJobConfig{
			IDPath: "JobId", StatusPath: "status", Succeeded: []string{"SUCCEEDED"},
			Poll: schemas.RelayJobPoll{Method: "POST", Path: "/status", Body: `{"JobId":"{{job.id}}"}`},
		}},
	}
	m, pipeline := newTestManager(t, cfg)

	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "svc", Method: "POST", Path: "/stream", Headers: map[string]string{}, Body: []byte(`{"q":1}`)})
	require.Nil(t, bErr)
	require.NotNil(t, res.Stream)
	_, _ = io.ReadAll(res.Stream)
	require.NoError(t, res.Stream.Close())
	assert.JSONEq(t, `{"q":1,"include_usage":true}`, gotBody)
	require.NotNil(t, pipeline.post[0].Usage)
	assert.InDelta(t, 0.02, pipeline.post[0].Usage.Cost, 1e-12)

	res, bErr = m.Serve(testCtx(t), Request{Endpoint: "svc", Method: "POST", Path: "/start", Headers: map[string]string{}, Body: []byte(`{"doc":"a"}`)})
	require.Nil(t, bErr)
	assert.JSONEq(t, `{"doc":"a","include_usage":true}`, gotBody)
	require.NotNil(t, res.Response.Usage.Job, "the start call still hands back its job")

	snap, err := ParseJobSnapshot(res.Response.Usage.Job.Params)
	require.NoError(t, err)
	assert.Equal(t, `{"JobId":"j-1"}`, string(snap.PollRequest("j-1").Body), "the sweeper's own poll is sent as configured, without the forced fields")
}

// A disabled route is refused with 404 before its body is looked at, so it never answers 400.
func TestServeDisabledRouteWinsOverBodyRefusal(t *testing.T) {
	cfg := bearerConfig("tavily", "http://127.0.0.1:1")
	cfg.BodyOverrides = map[string]json.RawMessage{"include_usage": json.RawMessage("true")}
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/search", Enabled: schemas.Ptr(false)}}
	m, pipeline := newTestManager(t, cfg)
	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: "POST", Path: "/search", Headers: map[string]string{}, Body: []byte(`query=x`)})
	require.NotNil(t, bErr)
	assert.Equal(t, http.StatusNotFound, *bErr.StatusCode)
	assert.Empty(t, pipeline.pre)
}

func BenchmarkMatchRoute(b *testing.B) {
	cfg := &schemas.RelayConfig{}
	for i := 0; i < 50; i++ {
		cfg.Routes = append(cfg.Routes, schemas.RelayRouteConfig{Method: "POST", Path: fmt.Sprintf("/v1/op%d/*", i)})
	}
	e := &endpoint{cfg: cfg, routes: compileRoutes(cfg)}
	b.ReportAllocs()
	for b.Loop() {
		_ = e.matchRoute("POST", "/v1/op49/x", nil)
	}
}

func BenchmarkExtractUsage(b *testing.B) {
	u := resolveUsage(&schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.001), UnitsPath: "usage.credits", CostPerUnit: schemas.Ptr(0.008)}, nil)
	body := []byte(`{"results":[1,2,3],"usage":{"credits":4}}`)
	b.ReportAllocs()
	for b.Loop() {
		_ = extractUsage(u, "application/json", body, usageFields{})
	}
}

func TestServeDisabledRouteIsRefused(t *testing.T) {
	called := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer upstream.Close()
	cfg := bearerConfig("tavily", upstream.URL)
	cfg.SkipRouteCheck = true
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/search", Enabled: schemas.Ptr(false)}}
	m, pipeline := newTestManager(t, cfg)

	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: "POST", Path: "/search", Headers: map[string]string{}})
	require.NotNil(t, bErr)
	assert.Equal(t, http.StatusNotFound, *bErr.StatusCode, "a disabled route refuses its requests even with relay-any-path on")
	assert.False(t, called)
	assert.Empty(t, pipeline.pre)

	_, bErr = m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: "POST", Path: "/other", Headers: map[string]string{}})
	assert.Nil(t, bErr, "other paths still relay")

	out, err := PreviewUsage(cfg, UsagePreviewInput{Method: "POST", Path: "/search"})
	require.NoError(t, err)
	assert.False(t, out.RouteAllowed)
}

// A dot segment (also ..;x) matches no ** route, so it cannot slip past a disabled /a/** to the
// relay-any-path fallback.
func TestServeDotSegmentCannotBypassADisabledRoute(t *testing.T) {
	called := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer upstream.Close()
	cfg := bearerConfig("files", upstream.URL)
	cfg.SkipRouteCheck = true
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "GET", Path: "/a/**", Enabled: schemas.Ptr(false)}}
	m, _ := newTestManager(t, cfg)
	for _, p := range []string{"/a/..;x/b", "/a/../b", "/a/./b"} {
		_, bErr := m.Serve(testCtx(t), Request{Endpoint: "files", Method: "GET", Path: p, Headers: map[string]string{}})
		require.NotNil(t, bErr, p)
		assert.Equal(t, http.StatusNotFound, *bErr.StatusCode, p)
	}
	assert.False(t, called)
	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "files", Method: "GET", Path: "/other/x", Headers: map[string]string{}})
	assert.Nil(t, bErr, "other paths still relay")

	// The Test tab says the same.
	out, err := PreviewUsage(cfg, UsagePreviewInput{Method: "GET", Path: "/a/..;x/b"})
	require.NoError(t, err)
	assert.False(t, out.RouteAllowed)
	assert.Contains(t, strings.Join(out.Notes, " "), ". or .. segment")
	out, err = PreviewUsage(cfg, UsagePreviewInput{Method: "GET", Path: "/other/x"})
	require.NoError(t, err)
	assert.True(t, out.RouteAllowed)
}

func TestServeReturnsResponseRecoveredByPostHook(t *testing.T) {
	cfg := bearerConfig("down", "http://127.0.0.1:1")
	cfg.SkipRouteCheck = true
	m, pipeline := newTestManager(t, cfg)
	pipeline.recover = &schemas.BifrostRelayResponse{StatusCode: http.StatusOK, Body: []byte("cached")}

	for _, headers := range []map[string]string{{}, {"accept": "text/event-stream"}} {
		res, bErr := m.Serve(testCtx(t), Request{Endpoint: "down", Method: "POST", Path: "/x", Headers: headers})
		require.Nil(t, bErr, "the post-hook replaced the error")
		require.NotNil(t, res)
		require.NotNil(t, res.Response, "buffered and stream-opening failures both hand back the recovered response")
		assert.Equal(t, "cached", string(res.Response.Body))
	}
}

func TestServeRefusesEmptyPostHookResult(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "{}") }))
	defer upstream.Close()
	cfg := bearerConfig("tavily", upstream.URL)
	cfg.SkipRouteCheck = true
	m, pipeline := newTestManager(t, cfg)
	pipeline.drop = true

	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: "POST", Path: "/search", Headers: map[string]string{}})
	assert.Nil(t, res, "a result with neither a response nor a stream would panic the relay")
	require.NotNil(t, bErr)
}

// TestServeReplyDecidesStreaming pins the streaming decision on the reply: a caller asking for SSE
// from an upstream that answers JSON is still billed from the JSON, and an event-stream reply streams.
func TestServeReplyDecidesStreaming(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"usage\":{\"credits\":3}}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[],"usage":{"credits":50}}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("search", upstream.URL)
	cfg.SkipRouteCheck = true
	cfg.ExtraHeaders = map[string]schemas.SecretVar{"Accept": *schemas.NewSecretVar("application/json")}
	cfg.Usage = &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.001), UnitsPath: "usage.credits", CostPerUnit: schemas.Ptr(0.008)}
	m, _ := newTestManager(t, cfg)

	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "search", Method: "POST", Path: "/search", Headers: map[string]string{"accept": "text/event-stream"}, Body: []byte(`{"stream":true}`)})
	require.Nil(t, bErr)
	require.NotNil(t, res.Response, "a JSON reply is buffered whatever the caller asked for")
	require.NotNil(t, res.Response.Usage)
	assert.InDelta(t, 0.001+50*0.008, res.Response.Usage.Cost, 1e-12, "the unit charge is read from the JSON reply")

	res, bErr = m.Serve(testCtx(t), Request{Endpoint: "search", Method: "POST", Path: "/sse", Headers: map[string]string{}})
	require.Nil(t, bErr)
	require.NotNil(t, res.Stream, "an event-stream reply is streamed")
	_, _ = io.ReadAll(res.Stream)
	require.NoError(t, res.Stream.Close())
}

func TestServeReadsModelUnderSentContentType(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "{}") }))
	defer upstream.Close()
	cfg := bearerConfig("llm", upstream.URL)
	cfg.SkipRouteCheck = true
	cfg.ExtraHeaders = map[string]schemas.SecretVar{"Content-Type": *schemas.NewSecretVar("application/json")}
	cfg.Usage = &schemas.RelayUsageConfig{ModelPath: "model"}
	m, pipeline := newTestManager(t, cfg)

	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "llm", Method: "POST", Path: "/chat", Body: []byte(`{"model":"gpt-x"}`)})
	require.Nil(t, bErr)
	require.Len(t, pipeline.pre, 1)
	assert.Equal(t, "gpt-x", pipeline.pre[0].Model, "with no caller Content-Type the upstream receives the operator's JSON one")

	// The relay's Content-Type wins over the caller's on the wire, so the body is read under it.
	_, bErr = m.Serve(testCtx(t), Request{Endpoint: "llm", Method: "POST", Path: "/chat", Headers: map[string]string{"content-type": "text/plain"}, Body: []byte(`{"model":"gpt-x"}`)})
	require.Nil(t, bErr)
	require.Len(t, pipeline.pre, 2)
	assert.Equal(t, "gpt-x", pipeline.pre[1].Model, "the relay's JSON content type is what is sent, so the body is read as JSON")
}

// The pre-hook sees, for each header the matched route matches on, the value that selected the
// route: the relay's own extra header beats the caller's copy, since that is what is sent, and a
// value read from the environment is handed over redacted.
func TestServeReportsMatchedHeaderValues(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "{}") }))
	defer upstream.Close()
	t.Setenv("RELAY_TEST_TENANT", "acme")
	cfg := bearerConfig("textract", upstream.URL)
	cfg.ExtraHeaders = map[string]schemas.SecretVar{
		"X-Amz-Target": *schemas.NewSecretVar("Textract.AnalyzeDocument"),
		"X-Tenant":     *schemas.NewSecretVar("env.RELAY_TEST_TENANT"),
	}
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/", Headers: map[string]string{"X-Amz-Target": "Textract.*", "X-Tenant": "*", "Content-Type": "application/x-amz-json-*"}},
		{Method: "POST", Path: "/plain"},
	}
	m, pipeline := newTestManager(t, cfg)

	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "textract", Method: "POST", Path: "/", Headers: map[string]string{"x-amz-target": "Textract.GetDocumentAnalysis", "content-type": "application/x-amz-json-1.1"}})
	require.Nil(t, bErr)
	require.Len(t, pipeline.pre, 1)
	assert.Equal(t, map[string]string{
		"x-amz-target": "Textract.AnalyzeDocument", // the relay's value wins over the caller's
		"x-tenant":     schemas.RedactedAttrValue,  // set by the relay from the environment: never copied into a row
		"content-type": "application/x-amz-json-1.1",
	}, pipeline.pre[0].RouteHeaders)

	_, bErr = m.Serve(testCtx(t), Request{Endpoint: "textract", Method: "POST", Path: "/plain", Headers: map[string]string{"x-amz-target": "Textract.GetDocumentAnalysis"}})
	require.Nil(t, bErr)
	require.Len(t, pipeline.pre, 2)
	assert.Nil(t, pipeline.pre[1].RouteHeaders, "a route without header matchers reports none")
}

// BenchmarkServeStreamBodyCapture compares the streamed relay path with content-log capture
// enabled against the default (capture disabled), per AGENTS.md's request-path cost rule: capture
// is opt-in, so the common case (disabled) must show no meaningful allocation increase.
func BenchmarkServeStreamBodyCapture(b *testing.B) {
	payload := strings.Repeat("data: {\"delta\":\"a\"}\n\n", 20)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, payload)
	}))
	defer upstream.Close()
	cfg := bearerConfig("llm", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/chat", Stream: schemas.Ptr(true)}}

	run := func(b *testing.B, capture bool) {
		m, pipeline := newTestManager(b, cfg)
		ctx := testCtx(b)
		if capture {
			ctx.SetValue(schemas.BifrostContextKeyRelayContentCapture, true)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, bErr := m.Serve(ctx, Request{Endpoint: "llm", Method: "POST", Path: "/chat", Headers: map[string]string{}})
			if bErr != nil {
				b.Fatal(bErr)
			}
			_, _ = io.ReadAll(res.Stream)
			_ = res.Stream.Close()
			// fakePipeline retains every request/response it sees (including each iteration's
			// capture buffer); clearing it each iteration keeps the benchmark measuring the
			// Serve/Read/Close path's own cost, not accumulated GC pressure from b.N retained
			// buffers that a real pipeline (which doesn't hold onto finished responses) never pays.
			pipeline.mu.Lock()
			pipeline.pre, pipeline.post, pipeline.postErr = pipeline.pre[:0], pipeline.post[:0], pipeline.postErr[:0]
			pipeline.mu.Unlock()
		}
	}

	b.Run("CaptureDisabled", func(b *testing.B) { run(b, false) })
	b.Run("CaptureEnabled", func(b *testing.B) { run(b, true) })
}

// TestGlobalProxyErrorRefusesEndpoint pins that an endpoint with no proxy_config of its own
// is refused when the global proxy it would inherit cannot be read, instead of going direct
// around a proxy the admin turned on. An endpoint with its own proxy_config is unaffected.
func TestGlobalProxyErrorRefusesEndpoint(t *testing.T) {
	m := NewManager(nil, nil)
	m.SetGlobalProxy(func() (*schemas.ProxyConfig, error) { return nil, errors.New("proxy URL names no host") })

	err := m.Upsert(bearerConfig("tavily", "https://search.example.com"))
	assert.ErrorIs(t, err, ErrInvalidConfig)
	assert.ErrorContains(t, err, "global proxy")
	assert.Empty(t, m.Names(), "an endpoint that would go direct must not go live")

	assert.ErrorContains(t, m.Replace([]*schemas.RelayConfig{bearerConfig("tavily", "https://search.example.com")}), "global proxy")
	assert.Empty(t, m.Names())

	own := bearerConfig("own", "https://search.example.com")
	own.ProxyConfig = &schemas.ProxyConfig{Type: schemas.EnvProxy}
	require.NoError(t, m.Upsert(own), "an endpoint with its own proxy_config never reads the global proxy")
}

// TestLargeBufferedReplyIsForwardedAsStream pins the large-payload response threshold on the relay,
// as FinalizeResponseWithLargeDetection applies it to an LLM reply: a reply the relay would buffer is
// forwarded as a stream once it is past the threshold (known length or not), arrives whole, and the
// log row keeps only a preview; a reply within it, or any reply with no threshold set, is buffered.
func TestLargeBufferedReplyIsForwardedAsStream(t *testing.T) {
	previous := largeResponsePreviewBytes
	largeResponsePreviewBytes = 16
	t.Cleanup(func() { largeResponsePreviewBytes = previous })
	big := strings.Repeat("a", 4096)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		body := big
		if r.URL.Query().Get("small") == "1" {
			body = "small reply"
		}
		if r.URL.Query().Get("chunked") == "1" {
			_, _ = io.WriteString(w, body[:len(body)/2])
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, body[len(body)/2:])
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(upstream.Close)
	ctxWith := func(threshold int64) *schemas.BifrostContext {
		ctx := testCtx(t)
		ctx.SetValue(schemas.BifrostContextKeyRelayContentCapture, true)
		if threshold > 0 {
			ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, threshold)
		}
		return ctx
	}
	for _, mode := range []struct {
		name   string
		stream *bool
	}{{"stream off", schemas.Ptr(false)}, {"auto", nil}} {
		for _, query := range []string{"", "chunked=1"} {
			t.Run(mode.name+" "+query, func(t *testing.T) {
				cfg := bearerConfig("big", upstream.URL)
				cfg.Routes = []schemas.RelayRouteConfig{{Method: "GET", Path: "/f", Stream: mode.stream}}
				m, pipeline := newTestManager(t, cfg)

				res, bErr := m.Serve(ctxWith(1024), Request{Endpoint: "big", Method: "GET", Path: "/f", RawQuery: query, Headers: map[string]string{}})
				require.Nil(t, bErr)
				require.NotNil(t, res.Stream, "a reply past the threshold is forwarded, not held")
				got, err := io.ReadAll(res.Stream)
				require.NoError(t, err)
				require.NoError(t, res.Stream.Close())
				assert.Equal(t, big, string(got), "the caller gets the whole reply, the bytes read while deciding included")
				require.Len(t, pipeline.post, 1)
				assert.True(t, pipeline.post[0].LargeResponse)
				assert.True(t, pipeline.post[0].Streamed)
				assert.Equal(t, big[:16], string(pipeline.post[0].Body), "the log row keeps a preview")
				assert.EqualValues(t, len(big), pipeline.post[0].BytesOut)

				small := query + "&small=1"
				res, bErr = m.Serve(ctxWith(1024), Request{Endpoint: "big", Method: "GET", Path: "/f", RawQuery: strings.TrimPrefix(small, "&"), Headers: map[string]string{}})
				require.Nil(t, bErr)
				require.NotNil(t, res.Response, "a reply within the threshold is buffered as before")
				assert.Equal(t, "small reply", string(res.Response.Body))
				assert.False(t, pipeline.post[1].LargeResponse)

				res, bErr = m.Serve(ctxWith(0), Request{Endpoint: "big", Method: "GET", Path: "/f", RawQuery: query, Headers: map[string]string{}})
				require.Nil(t, bErr)
				require.NotNil(t, res.Response, "with no threshold every reply is buffered, as in OSS")
				assert.Equal(t, big, string(res.Response.Body))
			})
		}
	}
}

// A caller's status check follows the large-response threshold as any reply does, as batch and
// video settle from what the normal path read: a small reply is read whole and can settle the job,
// a large one is handed off as a stream (still free) and left to the sweeper.
func TestLargeStatusCheckReplyIsHandedOff(t *testing.T) {
	big := `{"status":"done","pad":"` + strings.Repeat("a", 4096) + `"}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, big)
	}))
	t.Cleanup(upstream.Close)
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/start", Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"done"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}}},
		{Method: "GET", Path: "/jobs/**", Billable: schemas.Ptr(false)},
		{Method: "GET", Path: "/files/**", Billable: schemas.Ptr(false)},
	}
	m, pipeline := newTestManager(t, cfg)
	ctx := testCtx(t)
	ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(1024))

	res, bErr := m.Serve(ctx, Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j1", Headers: map[string]string{}})
	require.Nil(t, bErr)
	require.NotNil(t, res.Stream, "a large status reply is not held in memory")
	_, _ = io.ReadAll(res.Stream)
	require.NoError(t, res.Stream.Close())

	small := testCtx(t)
	small.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(1<<20))
	res, bErr = m.Serve(small, Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j1", Headers: map[string]string{}})
	require.Nil(t, bErr)
	require.NotNil(t, res.Response, "a reply under the threshold is read whole")
	require.NotNil(t, pipeline.post[len(pipeline.post)-1].JobStatusCheck, "so it can settle the job at once")
	assert.Equal(t, "j1", pipeline.post[len(pipeline.post)-1].JobStatusCheck.JobID)

	ctx = testCtx(t)
	ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(1024))
	res, bErr = m.Serve(ctx, Request{Endpoint: "jobs", Method: "GET", Path: "/files/f1", Headers: map[string]string{}})
	require.Nil(t, bErr)
	require.NotNil(t, res.Stream, "another large reply is still handed off")
	_, _ = io.ReadAll(res.Stream)
	require.NoError(t, res.Stream.Close())
}

// A status check is matched on the headers the upstream receives: the relay's own extra header
// wins over a caller's x-bf-eh-* copy of the same name.
func TestStatusCheckMatchesTheHeaderTheUpstreamReceives(t *testing.T) {
	cfg := bearerConfig("jobs", "https://jobs.example.com")
	cfg.ExtraHeaders = map[string]schemas.SecretVar{"X-Job": *schemas.NewSecretVar("A")}
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/start", Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"done"},
			Poll: schemas.RelayJobPoll{Method: "GET", Path: "/status", Headers: map[string]string{"X-Job": "{{job.id}}"}}}},
		{Method: "GET", Path: "/status", Billable: schemas.Ptr(false)},
	}
	e, err := newEndpoint(cfg, nil)
	require.NoError(t, err)
	req := &schemas.BifrostRelayRequest{Method: "GET", Path: "/status", Headers: map[string]string{}}
	assert.Equal(t, "A", e.statusCheckJobID(context.Background(), req), "the relay's header when the caller sends none")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{"x-job": {"B"}})
	assert.Equal(t, "A", e.statusCheckJobID(ctx, req), "the relay's header is what the upstream gets, whatever the caller sends")
}

// A status check answered as an event stream keeps streaming to the caller, as before: holding the
// reply could time out a long-lived stream, so the sweeper settles that job instead.
func TestEventStreamStatusCheckKeepsStreaming(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"status\":\"done\"}\n\n")
	}))
	t.Cleanup(upstream.Close)
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/start", Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"done"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}}},
		{Method: "GET", Path: "/jobs/**", Billable: schemas.Ptr(false)},
	}
	m, pipeline := newTestManager(t, cfg)
	res, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j1", Headers: map[string]string{}})
	require.Nil(t, bErr)
	require.NotNil(t, res.Stream, "streamed, not held")
	body, err := io.ReadAll(res.Stream)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"status":"done"`)
	require.NoError(t, res.Stream.Close())
	require.Len(t, pipeline.post, 1)
	assert.Nil(t, pipeline.post[0].JobStatusCheck, "a streamed reply settles nothing; the sweeper does")
}

// TestLargeReplyStaysBufferedWhenReadForUsage pins that a large reply is still read whole when
// the route reads something from its body (a priced field, or a job id): the fields can sit
// anywhere in the reply, so a hand-off would charge the default or lose the job. A route priced
// without reading the body is still handed off.
func TestLargeReplyStaysBufferedWhenReadForUsage(t *testing.T) {
	padding := strings.Repeat("a", 4096)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// The fields come after the padding, past any preview.
		_, _ = io.WriteString(w, `{"padding":"`+padding+`","JobId":"j-1","usage":{"credits":5}}`)
	}))
	t.Cleanup(upstream.Close)
	ctx := func() *schemas.BifrostContext {
		c := testCtx(t)
		c.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(1024))
		return c
	}
	for _, tc := range []struct {
		name     string
		route    schemas.RelayRouteConfig
		buffered bool
	}{
		{"priced from a reply field", schemas.RelayRouteConfig{Method: "POST", Path: "/r", Usage: &schemas.RelayUsageConfig{UnitsPath: "usage.credits", CostPerUnit: schemas.Ptr(0.5)}}, true},
		{"starts a job", schemas.RelayRouteConfig{Method: "POST", Path: "/r", Usage: &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.01)}, Job: &schemas.RelayJobConfig{
			IDPath: "JobId", StatusPath: "status", Succeeded: []string{"SUCCEEDED"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"},
		}}, true},
		{"flat fee only", schemas.RelayRouteConfig{Method: "POST", Path: "/r", Usage: &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.01)}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := bearerConfig("big", upstream.URL)
			cfg.Routes = []schemas.RelayRouteConfig{tc.route}
			m, pipeline := newTestManager(t, cfg)
			res, bErr := m.Serve(ctx(), Request{Endpoint: "big", Method: "POST", Path: "/r", Headers: map[string]string{}})
			require.Nil(t, bErr)
			if !tc.buffered {
				require.NotNil(t, res.Stream, "nothing is read from the body, so the reply is handed off")
				_, _ = io.ReadAll(res.Stream)
				require.NoError(t, res.Stream.Close())
				require.Len(t, pipeline.post, 1)
				assert.True(t, pipeline.post[0].LargeResponse)
				require.NotNil(t, pipeline.post[0].Usage)
				assert.InDelta(t, 0.01, pipeline.post[0].Usage.Cost, 1e-9)
				return
			}
			require.NotNil(t, res.Response, "the route reads the body, so the reply is held whole")
			require.Len(t, pipeline.post, 1)
			assert.False(t, pipeline.post[0].LargeResponse)
			require.NotNil(t, pipeline.post[0].Usage)
			if tc.route.Job != nil {
				require.NotNil(t, pipeline.post[0].Usage.Job, "the job id is read past the preview")
				assert.Equal(t, "j-1", pipeline.post[0].Usage.Job.ID)
			} else {
				assert.InDelta(t, 2.5, pipeline.post[0].Usage.Cost, 1e-9, "the units field is read past the preview")
			}
		})
	}
}

// TestServeAppliesTheRelaysHeadersLast pins the header precedence: the caller's x-bf-eh-* headers,
// its own headers over them, the relay's extra headers over both, and the credential last. x-bf-eh-*
// headers are forwarded whatever their name, each value on its own line.
func TestServeAppliesTheRelaysHeadersLast(t *testing.T) {
	var got http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.WriteString(w, "{}")
	}))
	defer upstream.Close()
	cfg := bearerConfig("docs", upstream.URL)
	cfg.SkipRouteCheck = true
	cfg.ExtraHeaders = map[string]schemas.SecretVar{
		"X-Tenant":  *schemas.NewSecretVar("operator"),
		"X-Version": *schemas.NewSecretVar("operator"),
		"X-Region":  *schemas.NewSecretVar("operator"),
	}
	m, _ := newTestManager(t, cfg)
	ctx := testCtx(t)
	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
		"x-version":        {"extra"},
		"x-tenant":         {"extra"},
		"x-mode":           {"extra"},
		"x-trace":          {"a", "b"},
		"x-upstream-token": {"tok"},
		"authorization":    {"Bearer extra"},
		"keep-alive":       {"timeout=5"},
	})
	_, bErr := m.Serve(ctx, Request{Endpoint: "docs", Method: "POST", Path: "/", Headers: map[string]string{"x-tenant": "caller", "x-mode": "caller"}})
	require.Nil(t, bErr)
	assert.Equal(t, "operator", got.Get("X-Region"), "an operator header nobody overrides is sent")
	assert.Equal(t, "operator", got.Get("X-Version"), "an x-bf-eh-* copy cannot replace the relay's header")
	assert.Equal(t, "operator", got.Get("X-Tenant"), "nor can the caller's own header")
	assert.Equal(t, "caller", got.Get("X-Mode"), "a header the relay does not set: the caller's own beats its x-bf-eh-* copy")
	assert.Equal(t, []string{"a", "b"}, got.Values("X-Trace"), "each x-bf-eh-* value is sent on its own line")
	assert.Equal(t, "tok", got.Get("X-Upstream-Token"), "an x-bf-eh-* header is forwarded whatever its name looks like")
	assert.Equal(t, "Bearer sk-endpoint", got.Get("Authorization"), "the credential is applied last and always wins")
	assert.Empty(t, got.Get("Keep-Alive"), "connection-level x-bf-eh-* headers are dropped, as SetExtraHeaders drops them")
}

// rawSpanRecorder is a spanRecorder whose connector asks for raw payloads, keeping the one span
// the relay attaches its bodies to.
type rawSpanRecorder struct {
	*spanRecorder
	span *schemas.Span
}

func (r *rawSpanRecorder) A2AContentDemand() (bool, bool)                    { return true, true }
func (r *rawSpanRecorder) SpanFromHandle(_ schemas.SpanHandle) *schemas.Span { return r.span }

// TestRelaySpanAttachesBodiesWhole pins that a relay span keeps the request and response bodies
// whole when a connector asks for raw payloads: the relay sets no size bound of its own on them.
func TestRelaySpanAttachesBodiesWhole(t *testing.T) {
	large := strings.Repeat("r", 2<<20) // past the 1 MiB bound relay spans used to apply
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, large)
	}))
	defer upstream.Close()
	cfg := bearerConfig("big", upstream.URL)
	cfg.SkipRouteCheck = true
	m, _ := newTestManager(t, cfg)
	rec := &rawSpanRecorder{spanRecorder: newSpanRecorder(), span: &schemas.Span{}}
	ctx := testCtx(t)
	ctx.SetValue(schemas.BifrostContextKeyTracer, schemas.Tracer(rec))
	ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-relay")
	_, bErr := m.Serve(ctx, Request{Endpoint: "big", Method: "POST", Path: "/", Headers: map[string]string{}, Body: []byte(large)})
	require.Nil(t, bErr)
	require.NotNil(t, rec.span.A2A, "the bodies are attached")
	assert.Len(t, rec.span.A2A.RawRequest, len(large))
	assert.Len(t, rec.span.A2A.RawResponse, len(large))
}

// TestStreamUsagePanicIsAnInternalError pins that a panic while reading a stream's usage ends the
// stream as Bifrost's own fault (bifrost_internal), never as a caller cancellation, and that the
// bytes read are still handed over.
func TestStreamUsagePanicIsAnInternalError(t *testing.T) {
	var gotErr *schemas.BifrostError
	finished := false
	s := &Stream{
		ctx:     testCtx(t),
		body:    io.NopCloser(strings.NewReader("")),
		reader:  strings.NewReader("data: {\"usage\":1}\n\n"),
		stop:    func() {},
		counted: true,
		framer:  &providerUtils.SSEFramer{},
		observe: func([]byte) *schemas.RelayUsage { panic("bad usage mapping") },
		finish: func(_ *schemas.BifrostRelayResponse, err *schemas.BifrostError) {
			finished, gotErr = true, err
		},
	}
	buf := make([]byte, 64)
	n, err := s.Read(buf)
	require.Error(t, err)
	assert.Equal(t, len("data: {\"usage\":1}\n\n"), n, "the bytes read are still handed over")
	require.True(t, finished)
	require.NotNil(t, gotErr)
	assert.Equal(t, schemas.ErrorTypeBifrostInternal, schemas.ClassifyErrorType(gotErr, schemas.RelayRequest))
}

// TestStreamUsagePanicAtEOFIsAnInternalError pins the same for the last event, which only completes
// when the upstream ends (no blank line after it) and is read when the framer is flushed: the panic
// does not escape Read, where the gateway would recover it as a cancellation.
func TestStreamUsagePanicAtEOFIsAnInternalError(t *testing.T) {
	var gotErr *schemas.BifrostError
	finished := false
	s := &Stream{
		ctx:     testCtx(t),
		body:    io.NopCloser(strings.NewReader("")),
		reader:  strings.NewReader("data: {\"usage\":1}"),
		stop:    func() {},
		counted: true,
		framer:  &providerUtils.SSEFramer{},
		observe: func([]byte) *schemas.RelayUsage { panic("bad usage mapping") },
		finish: func(_ *schemas.BifrostRelayResponse, err *schemas.BifrostError) {
			finished, gotErr = true, err
		},
	}
	buf := make([]byte, 64)
	var err error
	require.NotPanics(t, func() {
		for err == nil {
			_, err = s.Read(buf)
		}
	})
	require.Error(t, err)
	require.True(t, finished)
	require.NotNil(t, gotErr)
	assert.Equal(t, schemas.ErrorTypeBifrostInternal, schemas.ClassifyErrorType(gotErr, schemas.RelayRequest))
}

// A caller's method override would run a GET the relay does not charge as a POST it prices, so it
// is dropped, sent directly or as an x-bf-eh-* header.
func TestServeDropsCallerMethodOverride(t *testing.T) {
	var got http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.WriteString(w, "{}")
	}))
	defer upstream.Close()
	cfg := bearerConfig("google", upstream.URL)
	cfg.SkipRouteCheck = true
	m, _ := newTestManager(t, cfg)
	ctx := testCtx(t)
	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{"x-method-override": {"POST"}})
	_, bErr := m.Serve(ctx, Request{Endpoint: "google", Method: "GET", Path: "/v1/translate", Headers: map[string]string{
		"X-HTTP-Method-Override": "POST", "x-http-method": "POST", "x-other": "kept",
	}})
	require.Nil(t, bErr)
	assert.Empty(t, got.Get("X-HTTP-Method-Override"))
	assert.Empty(t, got.Get("X-HTTP-Method"))
	assert.Empty(t, got.Get("X-Method-Override"))
	assert.Equal(t, "kept", got.Get("X-Other"))
}

// A job poll is the operator's own request: its headers name the operation and the job, so they go
// over the relay's extra headers, which still win over a caller's.
func TestJobPollHeadersWinOverTheRelaysExtraHeaders(t *testing.T) {
	var got http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("textract", upstream.URL)
	cfg.SkipRouteCheck = true
	cfg.ExtraHeaders = map[string]schemas.SecretVar{
		"X-Amz-Target": *schemas.NewSecretVar("Textract.StartDocumentAnalysis"),
		"X-Job":        *schemas.NewSecretVar("A"),
		"X-Tenant":     *schemas.NewSecretVar("acme"),
	}
	m, _ := newTestManager(t, cfg)
	snap := &JobSnapshot{Job: schemas.RelayJobConfig{Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}",
		Headers: map[string]string{"X-Amz-Target": "Textract.GetDocumentAnalysis", "X-Job": "{{job.id}}"}}}}
	_, bErr := m.PollJob(testCtx(t), "textract", snap.PollRequest("B"))
	require.Nil(t, bErr)
	assert.Equal(t, "Textract.GetDocumentAnalysis", got.Get("X-Amz-Target"), "the poll's operation, not the relay's")
	assert.Equal(t, "B", got.Get("X-Job"), "the job the poll asks about, not the relay's value")
	assert.Equal(t, "acme", got.Get("X-Tenant"), "a relay header the poll does not set is still sent")
	assert.Equal(t, "Bearer sk-endpoint", got.Get("Authorization"), "the credential is applied last")
}

// A JSON body created for forced fields would be sent under the relay's own non-JSON Content-Type,
// which wins on the wire, so the call is refused rather than sent mislabelled.
func TestServeRefusesACreatedBodyUnderARelayNonJSONContentType(t *testing.T) {
	hits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = io.WriteString(w, "{}")
	}))
	defer upstream.Close()
	cfg := bearerConfig("forced", upstream.URL)
	cfg.SkipRouteCheck = true
	cfg.BodyOverrides = map[string]json.RawMessage{"include_usage": json.RawMessage("true")}
	cfg.ExtraHeaders = map[string]schemas.SecretVar{"Content-Type": *schemas.NewSecretVar("text/plain")}
	m, _ := newTestManager(t, cfg)
	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "forced", Method: "POST", Path: "/search", Headers: map[string]string{}})
	require.NotNil(t, bErr)
	require.NotNil(t, bErr.StatusCode)
	assert.Equal(t, http.StatusBadRequest, *bErr.StatusCode)
	assert.Contains(t, bErr.Error.Message, `Content-Type to "text/plain"`)
	assert.Zero(t, hits, "never reaches the upstream")

	// A JSON relay content type is kept for the created body, as before.
	cfg.ExtraHeaders = map[string]schemas.SecretVar{"Content-Type": *schemas.NewSecretVar("application/x-amz-json-1.1")}
	require.NoError(t, m.Upsert(cfg))
	_, bErr = m.Serve(testCtx(t), Request{Endpoint: "forced", Method: "POST", Path: "/search", Headers: map[string]string{}})
	require.Nil(t, bErr)
	assert.Equal(t, 1, hits)
}

// A job poll keeps a method override the operator configured (an API that reads its status that
// way); only a caller's is dropped.
func TestJobPollKeepsAConfiguredMethodOverride(t *testing.T) {
	var got http.Header
	var method string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, method = r.Header.Clone(), r.Method
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.SkipRouteCheck = true
	m, _ := newTestManager(t, cfg)
	snap := &JobSnapshot{Job: schemas.RelayJobConfig{Poll: schemas.RelayJobPoll{Method: "POST", Path: "/jobs/{{job.id}}",
		Headers: map[string]string{"X-HTTP-Method-Override": "GET"}}}}
	_, bErr := m.PollJob(testCtx(t), "jobs", snap.PollRequest("j-1"))
	require.Nil(t, bErr)
	assert.Equal(t, "POST", method)
	assert.Equal(t, "GET", got.Get("X-HTTP-Method-Override"), "the operator's configured override reaches the upstream")
}

// handshakeTimeoutErr is shaped as net/http's own TLS handshake timeout: a net.Error that times out.
type handshakeTimeoutErr struct{}

func (handshakeTimeoutErr) Error() string   { return "net/http: TLS handshake timeout" }
func (handshakeTimeoutErr) Timeout() bool   { return true }
func (handshakeTimeoutErr) Temporary() bool { return true }

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "i/o timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

// A timeout names timeout_seconds only when that limit fired: one well short of it came from a fixed
// connection limit, such as the TLS handshake, which raising timeout_seconds would not help.
func TestTimeoutMessageNamesOnlyTheLimitThatFired(t *testing.T) {
	limits := relayTimeouts{relay: "slow", wholeSeconds: 30, streamSeconds: 60}
	// A caller deadline at 28s with a 30s relay timeout is still the caller's: it came first.
	nearLimit := limits
	nearLimit.callerDeadline = time.Now().Add(-time.Millisecond)
	caller := transportError(context.DeadlineExceeded, 28*time.Second, nearLimit)
	assert.Equal(t, "the request's own deadline passed after 28 seconds", caller.Error.Message)
	// A caller deadline later than the relay's own leaves the relay's timeout to blame.
	late := limits
	late.callerDeadline = time.Now().Add(-time.Millisecond)
	relayFirst := transportError(context.DeadlineExceeded, 31*time.Second, late)
	assert.Contains(t, relayFirst.Error.Message, "raise timeout_seconds")
	// A streamed reply is not bounded by timeout_seconds once it started, so a long stream ended by
	// the caller's deadline is the caller's, even past the relay's timeout.
	stream := limits
	stream.streaming = true
	stream.callerDeadline = time.Now().Add(-time.Millisecond)
	streamed := transportError(context.DeadlineExceeded, 90*time.Second, stream)
	assert.Equal(t, "the request's own deadline passed after 90 seconds", streamed.Error.Message)
	// The TLS handshake limit fired: named as a connection timeout even with a relay timeout near it.
	near := relayTimeouts{relay: "slow", wholeSeconds: 11, streamSeconds: 60}
	handshake := transportError(&url.Error{Op: "Post", URL: "https://x", Err: handshakeTimeoutErr{}}, 10*time.Second, near)
	assert.Equal(t, "connecting to the upstream timed out after 10 seconds", handshake.Error.Message)
	dial := transportError(&net.OpError{Op: "dial", Net: "tcp", Err: timeoutNetErr{}}, 10*time.Second, near)
	assert.Equal(t, "connecting to the upstream timed out after 10 seconds", dial.Error.Message)
	early := transportError(timeoutNetErr{}, 10*time.Second, limits)
	assert.Equal(t, schemas.RequestTimedOut, *early.Error.Type, "still a timeout")
	assert.Equal(t, "connecting to the upstream timed out after 10 seconds", early.Error.Message)

	full := transportError(timeoutNetErr{}, 30*time.Second, limits)
	assert.Contains(t, full.Error.Message, "raise timeout_seconds", "the whole timeout ran out")
	own := transportError(context.DeadlineExceeded, 2*time.Second, limits)
	assert.Contains(t, own.Error.Message, "raise timeout_seconds", "the relay's own timer fired")
	idle := transportError(providerUtils.ErrStreamIdleTimeout, 2*time.Second, limits)
	assert.Contains(t, idle.Error.Message, "raise stream_idle_timeout_in_seconds")
}

// A Go SDK caller's own deadline that runs out before the relay's timeout names no relay setting,
// since raising timeout_seconds would not have helped.
func TestTimeoutFromTheCallersOwnDeadlineNamesNoSetting(t *testing.T) {
	released := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-released:
		}
	}))
	defer upstream.Close()
	defer close(released)
	cfg := bearerConfig("slow", upstream.URL)
	cfg.SkipRouteCheck = true
	cfg.Network = &schemas.RelayNetworkConfig{TimeoutSeconds: 60}
	m, _ := newTestManager(t, cfg)
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(300*time.Millisecond))
	t.Cleanup(ctx.Cancel)
	_, bErr := m.Serve(ctx, Request{Endpoint: "slow", Method: "POST", Path: "/x", Headers: map[string]string{}})
	require.NotNil(t, bErr)
	require.NotNil(t, bErr.Error)
	assert.Contains(t, bErr.Error.Message, "the request's own deadline passed")
	assert.NotContains(t, bErr.Error.Message, "timeout_seconds")
}

// A caller that sets its own stream idle timeout sees that value in the error, not the relay's.
func TestStreamIdleTimeoutNamesTheTimeoutEnforced(t *testing.T) {
	released := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-released:
		}
	}))
	defer upstream.Close()
	defer close(released)
	cfg := bearerConfig("slow", upstream.URL)
	cfg.Network = &schemas.RelayNetworkConfig{StreamIdleTimeoutInSeconds: 60}
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/events", Stream: schemas.Ptr(true)}}
	m, pipeline := newTestManager(t, cfg)
	ctx := testCtx(t)
	ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, time.Second)
	res, bErr := m.Serve(ctx, Request{Endpoint: "slow", Method: "POST", Path: "/events", Headers: map[string]string{}})
	require.Nil(t, bErr)
	_, err := io.ReadAll(res.Stream)
	require.Error(t, err)
	require.NoError(t, res.Stream.Close())
	require.Len(t, pipeline.postErr, 1)
	assert.Contains(t, pipeline.postErr[0].Error.Message, "sent nothing for 1 second, the stream idle timeout this request set")
	assert.NotContains(t, pipeline.postErr[0].Error.Message, "stream_idle_timeout_in_seconds", "the relay setting would not help")
}

// Editing a start route keeps its running jobs: they are filed under their status check, so the
// caller's check stays free and a retried start opens no second job. Editing the status check
// itself is a different call, so it names a different job.
func TestStartRouteEditKeepsRunningJobs(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "POST" {
			_, _ = io.WriteString(w, `{"id":"j-1"}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	job := &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}}
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/start", Job: job},
		{Method: "GET", Path: "/**", Billable: schemas.Ptr(true), Usage: &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.5)}},
	}
	m, _ := newTestManager(t, cfg)
	started := map[string]bool{}
	m.SetJobLookup(func(_ context.Context, relayName, routeKey, jobID string) (bool, error) {
		return started[relayName+"|"+routeKey+"|"+jobID], nil
	})
	start := func(path string, headers map[string]string) *schemas.RelayJobHandle {
		t.Helper()
		res, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "POST", Path: path, Headers: headers, Body: []byte(`{}`)})
		require.Nil(t, bErr)
		require.NotNil(t, res.Response.Usage)
		require.NotNil(t, res.Response.Usage.Job)
		return res.Response.Usage.Job
	}
	check := func() *Result {
		t.Helper()
		res, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}})
		require.Nil(t, bErr)
		return res
	}
	handle := start("/start", nil)
	started["jobs|"+handle.RouteKey+"|j-1"] = true
	require.NotNil(t, check().Response.JobStatusCheck, "free before the edit")

	// A new start path, a header matcher and a price: none of them is the status check.
	edited := *cfg
	edited.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/v2/start", Headers: map[string]string{"X-Op": "start*"}, Usage: &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.2)}, Job: job},
		cfg.Routes[1],
	}
	require.NoError(t, m.Upsert(&edited))
	res := check()
	require.NotNil(t, res.Response.JobStatusCheck, "the running job's status check stays free after the start route is edited")
	assert.Nil(t, res.Response.Usage, "and the priced catch-all does not charge it")
	assert.Equal(t, handle.RouteKey, start("/v2/start", map[string]string{"x-op": "start"}).RouteKey, "a retried start files the job where it already is, so it is not opened twice")

	// Editing the status check makes it another call, so it names another job.
	pollEdited := edited
	pollEdited.Routes = []schemas.RelayRouteConfig{edited.Routes[0], edited.Routes[1]}
	newJob := *job
	newJob.Poll = schemas.RelayJobPoll{Method: "GET", Path: "/v2/jobs/{{job.id}}"}
	pollEdited.Routes[0].Job = &newJob
	require.NoError(t, m.Upsert(&pollEdited))
	assert.NotEqual(t, handle.RouteKey, start("/v2/start", map[string]string{"x-op": "start"}).RouteKey)
}

// Routes sharing one status check read the same jobs, so a check names each job once.
func TestStatusCheckSharedByRoutesIsLookedUpOnce(t *testing.T) {
	poll := schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}
	job := func(price float64) *schemas.RelayJobConfig {
		return &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: poll,
			Usage: &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(price)}}
	}
	cfg := bearerConfig("jobs", "https://jobs.example.com")
	cfg.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/a", Job: job(0.1)}, {Method: "POST", Path: "/b", Job: job(0.2)}, {Method: "POST", Path: "/c", Job: job(0.3)},
	}
	e, err := newEndpoint(cfg, nil)
	require.NoError(t, err)
	candidates := e.statusCheckCandidates(context.Background(), &schemas.BifrostRelayRequest{Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}})
	require.Len(t, candidates, 1)
	assert.Equal(t, JobPollKey(poll), candidates[0].match.RouteKey)
	assert.Equal(t, "j-1", candidates[0].id)
}

type identityStub struct {
	user     *schemas.UserRef
	vk       *schemas.EntityRef
	teams    []schemas.EntityRef
	project  *schemas.EntityRef
	presents bool
}

func (i *identityStub) Credential() schemas.Credential     { return schemas.Credential{} }
func (i *identityStub) Presented() bool                    { return i.presents }
func (i *identityStub) User() *schemas.UserRef             { return i.user }
func (i *identityStub) VirtualKey() *schemas.EntityRef     { return i.vk }
func (i *identityStub) Teams() []schemas.EntityRef         { return i.teams }
func (i *identityStub) Customers() []schemas.EntityRef     { return nil }
func (i *identityStub) BusinessUnits() []schemas.EntityRef { return nil }
func (i *identityStub) Project() *schemas.EntityRef        { return i.project }

type grantStub struct{ identity schemas.Identity }

func (g *grantStub) Identity() schemas.Identity          { return g.identity }
func (g *grantStub) Access() schemas.Access              { return nil }
func (g *grantStub) Limits() schemas.Limits              { return nil }
func (g *grantStub) SetIdentity(i schemas.Identity) bool { g.identity = i; return true }
func (g *grantStub) SetAccess(schemas.Access) bool       { return false }
func (g *grantStub) SetLimits(schemas.Limits) bool       { return false }

// A relay span carries the same SpanEnrichment an LLM span does for the same key: the user, the
// app, and every team, not only the first one or none.
func TestRelaySpanCarriesTheLLMSpanEnrichment(t *testing.T) {
	ctx := testCtx(t)
	ctx.SetValue(schemas.BifrostContextKeyUserAgent, "claude-cli/1.0.0")
	ctx.SetGrant(&grantStub{identity: &identityStub{
		user:    &schemas.UserRef{ID: "u-1", Name: "Ada", Email: "ada@example.com"},
		vk:      &schemas.EntityRef{ID: "vk-1", Name: "team-key"},
		teams:   []schemas.EntityRef{{ID: "t-1", Name: "Search"}, {ID: "t-2", Name: "Docs"}},
		project: &schemas.EntityRef{ID: "p-1", Name: "Atlas"},
	}})
	llm := schemas.SpanEnrichmentFromContext(ctx)

	rec := &rawSpanRecorder{spanRecorder: newSpanRecorder(), span: &schemas.Span{}}
	setRelayGovernanceSpanAttrs(rec, "relay", ctx)
	e := rec.span.Enrichment
	require.NotNil(t, e, "the span carries the typed dimensions, as an LLM span does")
	assert.Equal(t, "u-1", e.UserID, "the user comes from the Grant")
	assert.Equal(t, "Ada", e.UserName)
	assert.Equal(t, "ada@example.com", e.UserEmail)
	assert.Equal(t, llm.App, e.App)
	assert.NotEmpty(t, e.App)
	assert.Equal(t, "vk-1", e.VirtualKeyID)
	assert.Equal(t, "t-1", e.TeamID, "the attributed team first")
	assert.Equal(t, []string{"t-1", "t-2"}, e.TeamIDs, "and every team")
	assert.Equal(t, []string{"Search", "Docs"}, e.TeamNames)
	assert.Equal(t, "Atlas", e.ProjectName)
	assert.Equal(t, "u-1", rec.span.Attributes[schemas.AttrBifrostUserID], "the attribute keys connectors read are written too")
	assert.Equal(t, []string{"t-1", "t-2"}, rec.span.Attributes[schemas.AttrBifrostTeamIDs])
}

// BenchmarkRelaySpanEnrichment measures building a relay span's SpanEnrichment once per call: no
// Grant, and a Grant naming a user and three teams.
func BenchmarkRelaySpanEnrichment(b *testing.B) {
	plain := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	granted := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	granted.SetGrant(&grantStub{identity: &identityStub{
		user:  &schemas.UserRef{ID: "u-1", Name: "Ada", Email: "ada@example.com"},
		vk:    &schemas.EntityRef{ID: "vk-1", Name: "team-key"},
		teams: []schemas.EntityRef{{ID: "t-1", Name: "A"}, {ID: "t-2", Name: "B"}, {ID: "t-3", Name: "C"}},
	}})
	for _, c := range []struct {
		name string
		ctx  *schemas.BifrostContext
	}{{"no grant", plain}, {"grant with 3 teams", granted}} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = relaySpanEnrichment(c.ctx)
			}
		})
	}
}

// The relay span carries its SpanEnrichment from its start, as an LLM span does, so nothing writes it
// at the end, when a streamed call's span closes on another goroutine alongside export.
func TestRelaySpanCarriesItsEnrichmentFromItsStart(t *testing.T) {
	ctx := testCtx(t)
	ctx.SetGrant(&grantStub{identity: &identityStub{vk: &schemas.EntityRef{ID: "vk-1", Name: "team-key"}}})
	rec := &rawSpanRecorder{spanRecorder: newSpanRecorder(), span: &schemas.Span{}}
	ctx.SetValue(schemas.BifrostContextKeyTracer, schemas.Tracer(rec))
	span := startRelaySpan(ctx, nil, &schemas.BifrostRelayRequest{RelayName: "r", Method: "POST"}, time.Now())
	require.NotNil(t, span)
	require.NotNil(t, rec.span.Enrichment, "set when the span starts, before the call ends")
	assert.Equal(t, "vk-1", rec.span.Enrichment.VirtualKeyID)
	before := rec.span.Enrichment
	span.end(ctx, nil, nil)
	assert.Same(t, before, rec.span.Enrichment, "the end does not write it again")
}

// fakeOAuthProvider answers the per-user OAuth lookups a relay makes from tokens held by identity.
// Methods a relay never calls are left to the embedded nil interface.
type fakeOAuthProvider struct {
	schemas.OAuth2Provider
	mu        sync.Mutex
	tokens    map[string]string // identity -> access token
	refreshTo map[string]string // identity -> token a forced refresh issues; absent means the refresh is rejected
	refreshes int
	flows     int
}

// GetUserAccessTokenByMode answers the token held for identity on a relay target.
func (f *fakeOAuthProvider) GetUserAccessTokenByMode(_ context.Context, _ schemas.MCPAuthMode, identity string, target schemas.CredentialTarget) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if target.Kind != schemas.CredentialTargetRelay {
		return "", fmt.Errorf("unexpected target kind %q", target.Kind)
	}
	if token, ok := f.tokens[identity]; ok {
		return token, nil
	}
	return "", schemas.ErrOAuth2TokenNotFound
}

// InitiateUserOAuthFlow counts the flow and names a fixed one.
func (f *fakeOAuthProvider) InitiateUserOAuthFlow(_ context.Context, _ string, _ schemas.CredentialTarget, _ string, _ schemas.MCPAuthMode, _, _ string) (*schemas.OAuth2FlowInitiation, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flows++
	return &schemas.OAuth2FlowInitiation{AuthorizeURL: "https://gateway.example.com/oauth/consent?flow=flow-1"}, "flow-1", nil
}

// ForceRefreshUserAccessToken issues the identity's next token, or drops its token as a rejected refresh does.
func (f *fakeOAuthProvider) ForceRefreshUserAccessToken(ctx *schemas.BifrostContext, target schemas.CredentialTarget) error {
	_, identity := target.CallerIdentity(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshes++
	if next, ok := f.refreshTo[identity]; ok {
		f.tokens[identity] = next
		return nil
	}
	delete(f.tokens, identity)
	return errors.New("invalid_grant")
}

// fakeHeadersProvider answers the per-user header lookups a relay makes from values held by identity.
type fakeHeadersProvider struct {
	schemas.MCPHeadersProvider
	values map[string]map[string]string // identity -> header values
	flows  int
}

// GetCredentialByMode answers the values held for identity.
func (f *fakeHeadersProvider) GetCredentialByMode(_ context.Context, mode schemas.MCPAuthMode, identity string, target schemas.CredentialTarget) (*schemas.MCPHeadersUserCredential, error) {
	if values, ok := f.values[identity]; ok {
		return &schemas.MCPHeadersUserCredential{Target: target, AuthMode: mode, Headers: values, Status: schemas.MCPHeadersUserCredentialStatusActive}, nil
	}
	return nil, schemas.ErrHeadersCredentialNotFound
}

// InitiateUserSubmissionFlow counts the flow and names a fixed one.
func (f *fakeHeadersProvider) InitiateUserSubmissionFlow(_ context.Context, _ schemas.MCPAuthMode, _ string, _ schemas.CredentialTarget, baseURL string) (*schemas.MCPHeadersFlowInitiation, error) {
	f.flows++
	return &schemas.MCPHeadersFlowInitiation{FlowID: "hflow-1", FrontendURL: baseURL + "/workspace/mcp-sessions/auth?flow=hflow-1"}, nil
}

// perUserCtx is a request context for the virtual key with row ID vkID, as the governance
// pre-hook leaves it, with the base URL flows are built from.
func perUserCtx(t testing.TB, vkID string) *schemas.BifrostContext {
	ctx := testCtx(t)
	if vkID != "" {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, vkID)
	}
	ctx.SetValue(schemas.BifrostContextKeyMCPCallbackBaseURL, "https://gateway.example.com")
	return ctx
}

// A per_user_oauth relay sends the token the virtual key signed in for, never the client's own
// Authorization; a key with none gets 401 relay_auth_required naming a sign-in, and nothing is sent.
func TestPerUserOAuthRelaySendsTheKeysOwnToken(t *testing.T) {
	var hits atomic.Int32
	var seen atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		seen.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer upstream.Close()
	cfg := &schemas.RelayConfig{Name: "crm", BaseURL: upstream.URL, Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserOAuth, OauthConfigID: "oc-1"}, Routes: []schemas.RelayRouteConfig{{Method: "POST", Path: "/v1/echo"}}}
	m, _ := newTestManager(t, cfg)
	oauth := &fakeOAuthProvider{tokens: map[string]string{"vk-alice": "at-alice"}}
	m.SetPerUserCredentials(oauth, &fakeHeadersProvider{})

	res, bErr := m.Serve(perUserCtx(t, "vk-alice"), Request{Endpoint: "crm", Method: "POST", Path: "/v1/echo", Headers: map[string]string{"authorization": "Bearer client-own"}})
	require.Nil(t, bErr)
	assert.Equal(t, 200, res.Response.StatusCode)
	assert.Equal(t, "Bearer at-alice", seen.Load())

	_, bErr = m.Serve(perUserCtx(t, "vk-bob"), Request{Endpoint: "crm", Method: "POST", Path: "/v1/echo"})
	require.NotNil(t, bErr)
	assert.Equal(t, 401, *bErr.StatusCode)
	assert.Equal(t, schemas.RelayAuthRequiredErrorType, *bErr.Type)
	require.NotNil(t, bErr.ExtraFields.RelayAuthRequired)
	assert.Equal(t, "oauth", bErr.ExtraFields.RelayAuthRequired.Kind)
	assert.Equal(t, "crm", bErr.ExtraFields.RelayAuthRequired.RelayName)
	assert.Equal(t, "flow-1", bErr.ExtraFields.RelayAuthRequired.SessionID)
	assert.Contains(t, bErr.Error.Message, bErr.ExtraFields.RelayAuthRequired.AuthorizeURL)
	assert.Equal(t, int32(1), hits.Load(), "a key with no token sends nothing upstream")
}

// The pre-hooks decide the grant before any credential is read: a refused key starts no flow, and
// a request with only an MCP session id has no identity the relay accepts.
func TestPerUserRelayChecksTheGrantAndIdentityBeforeAnyCredential(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("nothing may reach the upstream") }))
	defer upstream.Close()
	cfg := &schemas.RelayConfig{Name: "crm", BaseURL: upstream.URL, Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserOAuth, OauthConfigID: "oc-1"}, Routes: []schemas.RelayRouteConfig{{Method: "POST", Path: "/v1/echo"}}}
	m, pipeline := newTestManager(t, cfg)
	oauth := &fakeOAuthProvider{tokens: map[string]string{}}
	m.SetPerUserCredentials(oauth, &fakeHeadersProvider{})

	pipeline.deny = statusError(403, "no grant")
	_, bErr := m.Serve(perUserCtx(t, "vk-none"), Request{Endpoint: "crm", Method: "POST", Path: "/v1/echo"})
	require.NotNil(t, bErr)
	assert.Equal(t, 403, *bErr.StatusCode)
	assert.Zero(t, oauth.flows, "a key without the grant starts no flow")

	pipeline.deny = nil
	ctx := perUserCtx(t, "")
	ctx.SetValue(schemas.BifrostContextKeyMCPSessionID, "sess-1")
	_, bErr = m.Serve(ctx, Request{Endpoint: "crm", Method: "POST", Path: "/v1/echo"})
	require.NotNil(t, bErr)
	assert.Equal(t, 401, *bErr.StatusCode)
	assert.Contains(t, bErr.Error.Message, "requires an identity: sign in, or send a Virtual Key (x-bf-vk)")
	assert.Nil(t, bErr.ExtraFields.RelayAuthRequired)
	assert.Zero(t, oauth.flows)
}

// An upstream 401 on a per-user token is answered by one forced refresh and one retry carrying the
// new token, with the same body; a refresh the authorization server rejects answers
// relay_auth_required and sends the call no second time.
func TestPerUserOAuthRelayRefreshesOnceOnAnUpstream401(t *testing.T) {
	var mu sync.Mutex
	var auths, bodies []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		bodies = append(bodies, string(body))
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer at-new" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer upstream.Close()
	cfg := &schemas.RelayConfig{Name: "crm", BaseURL: upstream.URL, Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserOAuth, OauthConfigID: "oc-1"}, Routes: []schemas.RelayRouteConfig{{Method: "POST", Path: "/v1/echo"}}}
	m, _ := newTestManager(t, cfg)
	oauth := &fakeOAuthProvider{tokens: map[string]string{"vk-alice": "at-old", "vk-bob": "at-bob"}, refreshTo: map[string]string{"vk-alice": "at-new"}}
	m.SetPerUserCredentials(oauth, &fakeHeadersProvider{})

	res, bErr := m.Serve(perUserCtx(t, "vk-alice"), Request{Endpoint: "crm", Method: "POST", Path: "/v1/echo", Body: []byte(`{"q":1}`)})
	require.Nil(t, bErr)
	assert.Equal(t, 200, res.Response.StatusCode)
	assert.Equal(t, []string{"Bearer at-old", "Bearer at-new"}, auths)
	assert.Equal(t, []string{`{"q":1}`, `{"q":1}`}, bodies, "the retry replays the same body")
	assert.Equal(t, 1, oauth.refreshes)

	auths, bodies = nil, nil
	_, bErr = m.Serve(perUserCtx(t, "vk-bob"), Request{Endpoint: "crm", Method: "POST", Path: "/v1/echo"})
	require.NotNil(t, bErr)
	assert.Equal(t, 401, *bErr.StatusCode)
	require.NotNil(t, bErr.ExtraFields.RelayAuthRequired, "a rejected refresh sends the key to sign in again")
	assert.Equal(t, []string{"Bearer at-bob"}, auths, "the call is not sent a second time")
}

// A per_user_headers relay sends the declared headers' values the key submitted, over the client's
// own copies and their x-bf-eh copies; a key with none gets relay_auth_required naming a submission.
func TestPerUserHeadersRelaySendsTheKeysOwnValues(t *testing.T) {
	var seen atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Values("X-User-Key"))
		_, _ = w.Write([]byte(`{}`))
	}))
	defer upstream.Close()
	cfg := &schemas.RelayConfig{Name: "crm", BaseURL: upstream.URL, Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserHeaders, PerUserHeaderKeys: []string{"X-User-Key"}}, Routes: []schemas.RelayRouteConfig{{Method: "POST", Path: "/v1/echo"}}}
	m, _ := newTestManager(t, cfg)
	headers := &fakeHeadersProvider{values: map[string]map[string]string{"vk-alice": {"x-user-key": "alice-key"}}}
	m.SetPerUserCredentials(&fakeOAuthProvider{}, headers)

	ctx := perUserCtx(t, "vk-alice")
	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{"x-user-key": {"forged-eh"}})
	_, bErr := m.Serve(ctx, Request{Endpoint: "crm", Method: "POST", Path: "/v1/echo", Headers: map[string]string{"x-user-key": "forged"}})
	require.Nil(t, bErr)
	assert.Equal(t, []string{"alice-key"}, seen.Load())

	_, bErr = m.Serve(perUserCtx(t, "vk-bob"), Request{Endpoint: "crm", Method: "POST", Path: "/v1/echo"})
	require.NotNil(t, bErr)
	require.NotNil(t, bErr.ExtraFields.RelayAuthRequired)
	assert.Equal(t, "headers", bErr.ExtraFields.RelayAuthRequired.Kind)
	assert.Equal(t, []string{"x-user-key"}, bErr.ExtraFields.RelayAuthRequired.RequiredHeaderKeys)
	assert.Equal(t, "hflow-1", bErr.ExtraFields.RelayAuthRequired.SessionID)
}

// A job poll on a per-user relay carries its owner's token; an owner with none sends nothing and
// starts no flow, which PerUserNotConnected tells apart.
func TestPerUserRelayJobPollUsesTheOwnersCredential(t *testing.T) {
	var seen atomic.Value
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		seen.Store(r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"status":"done"}`))
	}))
	defer upstream.Close()
	cfg := &schemas.RelayConfig{Name: "crm", BaseURL: upstream.URL, Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserOAuth, OauthConfigID: "oc-1"}, Routes: []schemas.RelayRouteConfig{{Method: "POST", Path: "/v1/echo"}}}
	m, _ := newTestManager(t, cfg)
	oauth := &fakeOAuthProvider{tokens: map[string]string{"vk-bob": "at-bob"}}
	m.SetPerUserCredentials(oauth, &fakeHeadersProvider{})
	poll := JobPollRequest{Method: "GET", Path: "/v1/jobs/1"}

	owner := testCtx(t)
	owner.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-bob")
	res, bErr := m.PollJob(owner, "crm", poll)
	require.Nil(t, bErr)
	assert.Equal(t, 200, res.StatusCode)
	assert.Equal(t, "Bearer at-bob", seen.Load())

	gone := testCtx(t)
	gone.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-alice")
	_, bErr = m.PollJob(gone, "crm", poll)
	require.NotNil(t, bErr)
	assert.True(t, PerUserNotConnected(bErr))
	assert.Zero(t, oauth.flows, "a poll never starts a flow")
	assert.Equal(t, int32(1), hits.Load())

	_, bErr = m.PollJob(testCtx(t), "crm", poll)
	assert.True(t, PerUserNotConnected(bErr), "a job with no owner identity is not connected either")
}

// A per-user relay refuses its calls until the providers are wired, and a per_user_oauth relay
// whose OAuth client was never registered refuses them with a message an administrator can act on.
func TestPerUserRelayRefusesWithoutProvidersOrAnOAuthClient(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("nothing may reach the upstream") }))
	defer upstream.Close()
	cfg := &schemas.RelayConfig{Name: "crm", BaseURL: upstream.URL, Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserOAuth, OauthConfigID: "oc-1"}, Routes: []schemas.RelayRouteConfig{{Method: "POST", Path: "/v1/echo"}}}
	m, _ := newTestManager(t, cfg)
	_, bErr := m.Serve(perUserCtx(t, "vk-alice"), Request{Endpoint: "crm", Method: "POST", Path: "/v1/echo"})
	require.NotNil(t, bErr)
	assert.Contains(t, bErr.Error.Message, "per-user credentials are not available")

	pending := cfg.Clone()
	pending.Auth.OauthConfigID = ""
	require.NoError(t, m.Upsert(pending))
	m.SetPerUserCredentials(&fakeOAuthProvider{}, &fakeHeadersProvider{})
	_, bErr = m.Serve(perUserCtx(t, "vk-alice"), Request{Endpoint: "crm", Method: "POST", Path: "/v1/echo"})
	require.NotNil(t, bErr)
	assert.Contains(t, bErr.Error.Message, "has no registered OAuth client")
}
