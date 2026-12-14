package telemetry

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

// scrapeOver serves handler on an in-memory listener and performs one real HTTP scrape of it.
func scrapeOver(t *testing.T, handler fasthttp.RequestHandler, headers map[string]string) *http.Response {
	t.Helper()
	ln := fasthttputil.NewInmemoryListener()
	srv := &fasthttp.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Shutdown() })
	client := &http.Client{Transport: &http.Transport{
		Dial:               func(string, string) (net.Conn, error) { return ln.Dial() },
		DisableCompression: true, // keep Content-Encoding visible to the test
	}}
	req, err := http.NewRequest(http.MethodGet, "http://bifrost/metrics", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("scrape: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// promhttpScrape is the scrape the gateway served before serveMetrics: promhttp over the same gatherer.
func promhttpScrape(t *testing.T, g prometheus.Gatherer, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	promhttp.HandlerFor(g, promhttp.HandlerOpts{}).ServeHTTP(rec, req)
	return rec
}

func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	return out
}

// scrapeShape splits a text scrape into its family order (the TYPE lines) and its lines sorted,
// which is what a scrape pins when series within a family come in no fixed order.
func scrapeShape(body []byte) (families, lines []string) {
	lines = strings.Split(string(body), "\n")
	for _, l := range lines {
		if strings.HasPrefix(l, "# TYPE ") {
			families = append(families, l)
		}
	}
	slices.Sort(lines)
	return families, lines
}

// The streamed scrape must answer what promhttp answered for the same registry: same content
// type, same encoding choice and the same metrics, whatever the scraper asks for. Text scrapes
// list the same families in the same order with one header each; only the order of series
// within a family differs.
func TestServeMetricsMatchesPromhttp(t *testing.T) {
	p := newTestPlugin(t)
	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		Usage: &schemas.BifrostLLMUsage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5},
	}}
	resp.PopulateExtraFields(schemas.ChatCompletionRequest, "openai", "m", "m")
	ctx := newHookContext(schemas.ChatCompletionRequest)
	ctx.ResetUpstreamLatency()
	runAttempt(t, p, ctx, schemas.ChatCompletionRequest, func() {
		schemas.RecordQueueWait(ctx, 2*time.Millisecond)
		schemas.AddUpstreamLatency(ctx, 40*time.Millisecond)
	}, resp, nil)
	settle(t, p, 1)
	waitForCounter(t, p.registry, "bifrost_input_tokens_total", 3)
	waitForOverheadSeries(t, p, 1)
	// A counter and a histogram family that each span several batches.
	for i := range 2*scrapeBatch + 7 {
		p.ObserveWarmupRoutingEmbedding("openai", "model-"+strconv.Itoa(i), 0)
		p.HTTPRequestDuration.WithLabelValues("/v1/route-"+strconv.Itoa(i), "POST", "200").Observe(0.2)
	}

	// The plugin's families only: the Go and process collectors change between two scrapes.
	handler := func(ctx *fasthttp.RequestCtx) {
		serveMetrics(ctx, scrapeSource{families: p.scrapeFamilies, registry: p.registry}, nil)
	}
	cases := []struct {
		name     string
		headers  map[string]string
		encoding string
		exact    bool // gathered, so the bytes are promhttp's
	}{
		{name: "no headers"},
		{name: "prometheus text", headers: map[string]string{"Accept": "text/plain;version=0.0.4;q=0.5,*/*;q=0.1"}},
		{name: "gzip", headers: map[string]string{"Accept-Encoding": "gzip"}, encoding: "gzip"},
		{name: "gzip refused", headers: map[string]string{"Accept-Encoding": "gzip;q=0"}},
		{name: "identity tie", headers: map[string]string{"Accept-Encoding": "identity, gzip"}},
		{name: "gzip preferred", headers: map[string]string{"Accept-Encoding": "identity;q=0.5, gzip"}, encoding: "gzip"},
		{name: "unknown encoding", headers: map[string]string{"Accept-Encoding": "br"}},
		{name: "protobuf", headers: map[string]string{"Accept": "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited"}, exact: true},
		{name: "openmetrics is not offered", headers: map[string]string{"Accept": "application/openmetrics-text;version=1.0.0"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := promhttpScrape(t, p.registry, tc.headers)
			got := scrapeOver(t, handler, tc.headers)
			body, err := io.ReadAll(got.Body)
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			if got.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", got.StatusCode, body)
			}
			if g, w := got.Header.Get("Content-Type"), want.Header().Get("Content-Type"); g != w {
				t.Errorf("Content-Type = %q, promhttp sent %q", g, w)
			}
			if g, w := got.Header.Get("Content-Encoding"), want.Header().Get("Content-Encoding"); g != w || g != tc.encoding {
				t.Errorf("Content-Encoding = %q, promhttp sent %q, want %q", g, w, tc.encoding)
			}
			// Streamed: the length is not known when the headers go out.
			if got.ContentLength != -1 {
				t.Errorf("Content-Length = %d, want a chunked body", got.ContentLength)
			}
			wantBody := want.Body.Bytes()
			if tc.encoding == "gzip" {
				body, wantBody = gunzip(t, body), gunzip(t, wantBody)
			}
			if tc.exact {
				if len(body) == 0 || !bytes.Equal(body, wantBody) {
					t.Errorf("body differs from promhttp's: got %d bytes, want %d", len(body), len(wantBody))
				}
				return
			}
			families, lines := scrapeShape(body)
			wantFamilies, wantLines := scrapeShape(wantBody)
			if len(families) == 0 || !slices.Equal(families, wantFamilies) {
				t.Errorf("families = %q, promhttp sent %q", families, wantFamilies)
			}
			if !slices.Equal(lines, wantLines) {
				t.Errorf("lines differ from promhttp's: got %d (%d bytes), want %d (%d bytes)", len(lines), len(body), len(wantLines), len(wantBody))
			}
		})
	}
}

// A gather that fails answers 500 with the error, as promhttp did, instead of an empty 200.
func TestServeMetricsGatherError(t *testing.T) {
	failing := prometheus.GathererFunc(func() ([]*dto.MetricFamily, error) {
		return nil, errors.New("collector broke")
	})
	resp := scrapeOver(t, func(ctx *fasthttp.RequestCtx) {
		serveMetrics(ctx, scrapeSource{rest: prometheus.Gatherers{failing}}, nil)
	}, nil)
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	if !bytes.Contains(body, []byte("collector broke")) {
		t.Errorf("body = %q, want the gather error", body)
	}
}

// A failure after the body has started must reach the scraper as an error. Ending the chunked
// body normally would hand it a short scrape that looks complete.
func TestServeMetricsFailureMidStreamBreaksTheBody(t *testing.T) {
	// Larger than the write buffer, so part of the body is on the wire before the failure.
	good := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "bifrost_test_gauge", Help: "A gauge."}, []string{"n"})
	for i := range 4000 {
		good.WithLabelValues(strconv.Itoa(i)).Set(1)
	}
	src := scrapeSource{families: []scrapeFamily{
		{name: "bifrost_test_gauge", help: "A gauge.", typ: dto.MetricType_GAUGE, collector: good},
		{name: "bifrost_test_gauge_broken", help: "Cannot be written.", typ: dto.MetricType_GAUGE, collector: brokenCollector{}},
	}}
	sized := make(chan int64, 1)
	resp := scrapeOver(t, func(ctx *fasthttp.RequestCtx) {
		serveMetrics(ctx, src, func(n int64) { sized <- n })
	}, nil)
	body, err := io.ReadAll(resp.Body)
	if err == nil {
		t.Fatalf("body read succeeded with %d bytes, want an error: the scrape was cut short", len(body))
	}
	if !bytes.Contains(body, []byte("# TYPE bifrost_test_gauge gauge\nbifrost_test_gauge{n=")) {
		t.Errorf("body starts %q, want the family written before the failure", body[:min(len(body), 80)])
	}
	select {
	case n := <-sized:
		t.Errorf("response size %d recorded for a scrape that failed", n)
	case <-time.After(50 * time.Millisecond):
	}
}

// brokenCollector yields one metric that fails when it is written.
type brokenCollector struct{}

func (brokenCollector) Describe(chan<- *prometheus.Desc) {}

func (brokenCollector) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.NewInvalidMetric(prometheus.NewDesc("bifrost_test_gauge_broken", "Cannot be written.", nil, nil), errors.New("metric broke"))
}

// A scraper that goes away mid-scrape must not leave the encoder goroutine behind.
func TestServeMetricsStopsWhenScraperLeaves(t *testing.T) {
	p := newTestPlugin(t)
	for i := range 2000 { // enough text to outgrow the write buffer
		p.ObserveWarmupRoutingEmbedding("openai", "model-"+strconv.Itoa(i), 0)
	}
	var req fasthttp.Request
	req.SetRequestURI("http://bifrost/metrics")
	var ctx fasthttp.RequestCtx
	ctx.Init(&req, nil, nil)
	idle := runtime.NumGoroutine()
	p.ServeMetrics(&ctx)
	if err := ctx.Response.BodyWriteTo(failingWriter{}); err == nil {
		t.Fatal("BodyWriteTo succeeded against a writer that always fails")
	}
	for deadline := time.Now().Add(3 * time.Second); runtime.NumGoroutine() > idle; {
		if time.Now().After(deadline) {
			t.Fatalf("goroutines = %d, want %d: the encoder is still running", runtime.NumGoroutine(), idle)
		}
		time.Sleep(time.Millisecond)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("scraper went away") }

// The HTTP middleware cannot size a streamed body, so the handler records it.
func TestServeMetricsRecordsResponseSize(t *testing.T) {
	p := newTestPlugin(t)
	resp := scrapeOver(t, func(ctx *fasthttp.RequestCtx) {
		ctx.SetUserValue(string(schemas.BifrostContextKeyHTTPRoute), "/metrics")
		p.ServeMetrics(ctx)
	}, map[string]string{"Accept-Encoding": "gzip"})
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for histogramSampleCount(t, p.registry, "http_response_size_bytes") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("http_response_size_bytes was not observed for the scrape")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The size on the wire: the compressed bytes, as Content-Length used to report.
	if got := histogramSum(t, p.registry, "http_response_size_bytes"); got != float64(len(body)) {
		t.Errorf("http_response_size_bytes sum = %v, want the %d bytes sent", got, len(body))
	}
}

// ServeMetrics covers the plugin's metrics, the Go and process collectors and what the transport
// adds. A transport family named like one of the plugin's joins it under one header.
func TestServeMetricsCombinesGatherers(t *testing.T) {
	p := newTestPlugin(t)
	p.ObserveWarmupRoutingEmbedding("openai", "text-embedding-3-small", 0)
	extra := prometheus.NewRegistry()
	gauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: "transport_extra_gauge", Help: "From an extra gatherer."})
	shared := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "bifrost_routing_embedding_requests_total", Help: "Shared."}, []string{"source"})
	extra.MustRegister(gauge, shared)
	shared.WithLabelValues("transport").Inc()

	resp := scrapeOver(t, func(ctx *fasthttp.RequestCtx) { p.ServeMetrics(ctx, extra) }, nil)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	for _, name := range []string{"bifrost_routing_embedding_requests_total", "go_goroutines", "transport_extra_gauge"} {
		if !bytes.Contains(body, []byte("\n"+name)) {
			t.Errorf("scrape is missing %s", name)
		}
	}
	if n := bytes.Count(body, []byte("# TYPE bifrost_routing_embedding_requests_total ")); n != 1 {
		t.Errorf("bifrost_routing_embedding_requests_total has %d TYPE lines, want 1", n)
	}
	for _, series := range []string{`model="text-embedding-3-small"`, `bifrost_routing_embedding_requests_total{source="transport"} 1`} {
		if !bytes.Contains(body, []byte(series)) {
			t.Errorf("scrape is missing the series %s", series)
		}
	}
	families, _ := scrapeShape(body)
	if !slices.IsSorted(families) {
		t.Errorf("families are not in name order: %q", families)
	}
}

// A registry the caller supplied may hold collectors the plugin does not know; they are served too.
func TestServeMetricsServesASuppliedRegistryWhole(t *testing.T) {
	reg := prometheus.NewRegistry()
	foreign := prometheus.NewGauge(prometheus.GaugeOpts{Name: "embedder_gauge", Help: "Registered by the embedder."})
	reg.MustRegister(foreign)
	p, err := Init(&Config{Registry: reg}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	p.ObserveWarmupRoutingEmbedding("openai", "text-embedding-3-small", 0)
	resp := scrapeOver(t, func(ctx *fasthttp.RequestCtx) { p.ServeMetrics(ctx) }, nil)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	for _, name := range []string{"embedder_gauge", "bifrost_routing_embedding_requests_total", "go_goroutines"} {
		if !bytes.Contains(body, []byte("\n"+name)) {
			t.Errorf("scrape is missing %s", name)
		}
	}
}

// Collectors added to or removed from the plugin's own registry after Init show in the scrape.
func TestServeMetricsFollowsChangesToTheRegistry(t *testing.T) {
	p := newTestPlugin(t)
	p.ObserveWarmupRoutingEmbedding("openai", "text-embedding-3-small", 0)
	scrape := func(accept string) []byte {
		t.Helper()
		resp := scrapeOver(t, func(ctx *fasthttp.RequestCtx) { p.ServeMetrics(ctx) }, map[string]string{"Accept": accept})
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return body
	}
	formats := []string{"text/plain", "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited"}
	want := func(step string, present, absent []string) {
		t.Helper()
		for _, accept := range formats {
			body := scrape(accept)
			for _, name := range present {
				if !bytes.Contains(body, []byte(name)) {
					t.Errorf("%s, Accept %q: scrape is missing %s", step, accept, name)
				}
			}
			for _, name := range absent {
				if bytes.Contains(body, []byte(name)) {
					t.Errorf("%s, Accept %q: scrape still has %s", step, accept, name)
				}
			}
		}
	}
	if len(p.streamedFamilies()) == 0 {
		t.Fatal("an untouched registry is not written family by family")
	}
	want("after Init", []string{"bifrost_routing_embedding_requests_total"}, []string{"embedder_gauge"})

	added := prometheus.NewGauge(prometheus.GaugeOpts{Name: "embedder_gauge", Help: "Registered after Init."})
	p.GetRegistry().MustRegister(added)
	want("after a collector is added", []string{"embedder_gauge", "bifrost_routing_embedding_requests_total", "go_goroutines"}, nil)

	if !p.GetRegistry().Unregister(p.RoutingEmbeddingRequestsTotal) {
		t.Fatal("the routing embedding counter was not registered")
	}
	want("after one of the plugin's is removed", []string{"embedder_gauge"}, []string{"bifrost_routing_embedding_requests_total"})

	if !p.GetRegistry().Unregister(added) {
		t.Fatal("the added collector was not registered")
	}
	want("after both are removed", []string{"go_goroutines"}, []string{"embedder_gauge", "bifrost_routing_embedding_requests_total"})
}

// The header lines are dropped wherever the writes happen to split them.
func TestHeaderSkipperDropsLeadingComments(t *testing.T) {
	const in = "# HELP m A metric.\n# TYPE m counter\nm{a=\"#1\"} 1\nm{a=\"2\"} 2\n"
	const want = "m{a=\"#1\"} 1\nm{a=\"2\"} 2\n"
	for cut := 0; cut <= len(in); cut++ {
		var out bytes.Buffer
		s := &headerSkipper{w: &out}
		for _, part := range []string{in[:cut], in[cut:]} {
			if n, err := s.Write([]byte(part)); err != nil || n != len(part) {
				t.Fatalf("cut %d: Write = %d, %v, want %d", cut, n, err, len(part))
			}
		}
		if out.String() != want {
			t.Fatalf("cut %d: got %q, want %q", cut, out.String(), want)
		}
	}
}
