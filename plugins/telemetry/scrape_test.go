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
	"strconv"
	"testing"
	"time"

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

// The streamed scrape must answer what promhttp answered for the same registry: same content
// type, same encoding choice and the same bytes, whatever the scraper asks for.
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

	// p.registry only: the Go and process collectors change between two scrapes.
	handler := func(ctx *fasthttp.RequestCtx) { serveMetrics(ctx, p.registry, nil) }
	cases := []struct {
		name     string
		headers  map[string]string
		encoding string
	}{
		{name: "no headers"},
		{name: "prometheus text", headers: map[string]string{"Accept": "text/plain;version=0.0.4;q=0.5,*/*;q=0.1"}},
		{name: "gzip", headers: map[string]string{"Accept-Encoding": "gzip"}, encoding: "gzip"},
		{name: "gzip refused", headers: map[string]string{"Accept-Encoding": "gzip;q=0"}},
		{name: "identity tie", headers: map[string]string{"Accept-Encoding": "identity, gzip"}},
		{name: "gzip preferred", headers: map[string]string{"Accept-Encoding": "identity;q=0.5, gzip"}, encoding: "gzip"},
		{name: "unknown encoding", headers: map[string]string{"Accept-Encoding": "br"}},
		{name: "protobuf", headers: map[string]string{"Accept": "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited"}},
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
			if len(body) == 0 || !bytes.Equal(body, wantBody) {
				t.Errorf("body differs from promhttp's: got %d bytes, want %d", len(body), len(wantBody))
			}
		})
	}
}

// A gather that fails answers 500 with the error, as promhttp did, instead of an empty 200.
func TestServeMetricsGatherError(t *testing.T) {
	failing := prometheus.GathererFunc(func() ([]*dto.MetricFamily, error) {
		return nil, errors.New("collector broke")
	})
	resp := scrapeOver(t, func(ctx *fasthttp.RequestCtx) { serveMetrics(ctx, failing, nil) }, nil)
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
	name, help, typ := "bifrost_test_gauge", "A gauge.", dto.MetricType_GAUGE
	label, value := "n", 1.0
	// Larger than the write buffer, so part of the body is on the wire before the failure.
	good := &dto.MetricFamily{Name: &name, Help: &help, Type: &typ}
	for i := range 4000 {
		v := strconv.Itoa(i)
		good.Metric = append(good.Metric, &dto.Metric{Label: []*dto.LabelPair{{Name: &label, Value: &v}}, Gauge: &dto.Gauge{Value: &value}})
	}
	bad := &dto.MetricFamily{Name: &name, Help: &help, Type: &typ} // no metrics: the encoder rejects it
	broken := prometheus.GathererFunc(func() ([]*dto.MetricFamily, error) {
		return []*dto.MetricFamily{good, bad}, nil
	})
	sized := make(chan int64, 1)
	resp := scrapeOver(t, func(ctx *fasthttp.RequestCtx) {
		serveMetrics(ctx, broken, func(n int64) { sized <- n })
	}, nil)
	body, err := io.ReadAll(resp.Body)
	if err == nil {
		t.Fatalf("body read succeeded with %d bytes, want an error: the scrape was cut short", len(body))
	}
	if !bytes.Contains(body, []byte(`bifrost_test_gauge{n="0"} 1`)) {
		t.Errorf("body starts %q, want the family written before the failure", body[:min(len(body), 80)])
	}
	select {
	case n := <-sized:
		t.Errorf("response size %d recorded for a scrape that failed", n)
	case <-time.After(50 * time.Millisecond):
	}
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

// ServeMetrics covers the plugin's registry, the Go and process collectors and what the transport adds.
func TestServeMetricsCombinesGatherers(t *testing.T) {
	p := newTestPlugin(t)
	p.ObserveWarmupRoutingEmbedding("openai", "text-embedding-3-small", 0)
	extra := prometheus.NewRegistry()
	gauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: "transport_extra_gauge", Help: "From an extra gatherer."})
	extra.MustRegister(gauge)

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
}
