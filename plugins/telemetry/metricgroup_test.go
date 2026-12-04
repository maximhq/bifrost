package telemetry

import (
	"bytes"
	"fmt"
	"hash/maphash"
	"math"
	"math/rand"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
)

// groupFixture is the same metrics twice: as a metric group and as client_golang vectors.
type groupFixture struct {
	group                 *metricGroup
	requests, errors      *groupCounter
	latency, queue        *groupHistogram
	registry              *prometheus.Registry
	families              []scrapeFamily
	refRequests, refError *prometheus.CounterVec
	refLatency, refQueue  *prometheus.HistogramVec
	refRegistry           *prometheus.Registry
}

var groupFixtureBuckets = []float64{0.1, 0.5, 1, 5}

// newGroupFixture declares a plain counter and histogram, and a counter and histogram with
// labels of their own between the first two group labels and the last, as bifrost_* metrics have.
func newGroupFixture() *groupFixture {
	base := []string{"provider", "virtual_key_id", "env"}
	f := &groupFixture{group: newMetricGroup(base, 2, "virtual_key_id"), registry: prometheus.NewRegistry(), refRegistry: prometheus.NewRegistry()}
	f.requests = f.group.NewCounter("t_requests_total", "Requests.")
	f.errors = f.group.NewCounter("t_errors_total", "Errors.", "status_code", "error_type")
	f.latency = f.group.NewHistogram("t_latency_seconds", "Latency.", groupFixtureBuckets, "is_success")
	f.queue = f.group.NewHistogram("t_queue_seconds", "Queue wait.", groupFixtureBuckets)
	f.registry.MustRegister(f.requests, f.errors, f.latency, f.queue)
	f.families = []scrapeFamily{
		{name: "t_errors_total", help: "Errors.", typ: dto.MetricType_COUNTER, collector: f.errors},
		{name: "t_latency_seconds", help: "Latency.", typ: dto.MetricType_HISTOGRAM, collector: f.latency},
		{name: "t_queue_seconds", help: "Queue wait.", typ: dto.MetricType_HISTOGRAM, collector: f.queue},
		{name: "t_requests_total", help: "Requests.", typ: dto.MetricType_COUNTER, collector: f.requests},
	}

	f.refRequests = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "t_requests_total", Help: "Requests."}, base)
	f.refError = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "t_errors_total", Help: "Errors."}, []string{"provider", "virtual_key_id", "status_code", "error_type", "env"})
	f.refLatency = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "t_latency_seconds", Help: "Latency.", Buckets: groupFixtureBuckets}, []string{"provider", "virtual_key_id", "is_success", "env"})
	f.refQueue = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "t_queue_seconds", Help: "Queue wait.", Buckets: groupFixtureBuckets}, base)
	f.refRegistry.MustRegister(f.refRequests, f.refError, f.refLatency, f.refQueue)
	return f
}

// apply records one observation, chosen by op, in the group and in the client_golang vectors.
func (f *groupFixture) apply(op, key int, v float64) {
	provider, vk, env := "openai", "vk-"+strconv.Itoa(key), "prod"
	switch op % 5 {
	case 0:
		f.requests.WithLabelValues(provider, vk, env).Inc()
		f.refRequests.WithLabelValues(provider, vk, env).Inc()
	case 1:
		f.requests.WithLabelValues(provider, vk, env).Add(v)
		f.refRequests.WithLabelValues(provider, vk, env).Add(v)
	case 2:
		code := strconv.Itoa(400 + key%3)
		f.errors.WithLabelValues(provider, vk, code, "rate_limit", env).Inc()
		f.refError.WithLabelValues(provider, vk, code, "rate_limit", env).Inc()
	case 3:
		ok := strconv.FormatBool(key%2 == 0)
		f.latency.WithLabelValues(provider, vk, ok, env).Observe(v)
		f.refLatency.WithLabelValues(provider, vk, ok, env).Observe(v)
	case 4:
		f.queue.WithLabelValues(provider, vk, env).Observe(v)
		f.refQueue.WithLabelValues(provider, vk, env).Observe(v)
	}
}

// compare fails unless the group and the vectors give the same scrape, both through a registry
// gather and through the family writer a /metrics scrape uses.
func (f *groupFixture) compare(t *testing.T) {
	t.Helper()
	text := func(reg *prometheus.Registry, families []scrapeFamily) []byte {
		var mfs []*dto.MetricFamily
		if families == nil {
			var err error
			if mfs, err = reg.Gather(); err != nil {
				t.Fatalf("Gather: %v", err)
			}
		}
		var buf bytes.Buffer
		if _, err := encodeMetrics(&buf, mfs, families, expfmt.NewFormat(expfmt.TypeTextPlain), false); err != nil {
			t.Fatalf("encodeMetrics: %v", err)
		}
		return buf.Bytes()
	}
	want := text(f.refRegistry, nil)
	wantFamilies, wantLines := scrapeShape(want)
	if len(wantFamilies) == 0 {
		t.Fatal("the client_golang vectors hold nothing to compare")
	}
	// A gather sorts series, so the group's gathered output must be the vectors' byte for byte.
	if got := text(f.registry, nil); !bytes.Equal(got, want) {
		t.Errorf("gathered group differs from client_golang:\n got: %s\nwant: %s", got, want)
	}
	families, lines := scrapeShape(text(nil, f.families))
	if !slices.Equal(families, wantFamilies) || !slices.Equal(lines, wantLines) {
		t.Errorf("streamed group differs from client_golang: %d families and %d lines, want %d and %d", len(families), len(lines), len(wantFamilies), len(wantLines))
	}
}

// A group must scrape exactly as client_golang vectors given the same observations do: the same
// series, the same values, and no series for a metric a label set never recorded.
func TestMetricGroupMatchesClientGolang(t *testing.T) {
	f := newGroupFixture()
	rng := rand.New(rand.NewSource(1))
	// Eighths, so sums are exact: client_golang adds whole and fractional amounts separately,
	// which can differ from one running sum in the last digit.
	for range 20000 {
		f.apply(rng.Intn(5), rng.Intn(300), float64(rng.Intn(64))/8)
	}
	// A counter given only zero is still exported; a key with one metric gets no others.
	f.apply(1, 9001, 0)
	f.apply(4, 9002, 7)
	f.compare(t)
}

// Label sets with the same hash must stay separate records.
func TestMetricGroupKeepsCollidingLabelSetsApart(t *testing.T) {
	f := newGroupFixture()
	f.group.hash = func(maphash.Seed, []string, []string) uint64 { return 7 }
	for key := range 50 {
		for op := range 5 {
			f.apply(op, key, float64(key)/10)
		}
	}
	f.compare(t)
}

// Label values are packed into one string per record, so values that join to the same text, or
// hold any byte at all, must still be separate series.
func TestMetricGroupKeepsValueBoundaries(t *testing.T) {
	sets := [][3]string{{"ab", "c", "d"}, {"a", "bc", "d"}, {"a", "b", "cd"}, {"", "abc", "d"}, {"abc", "", "d"}, {"a\x01b", "c", "d"}, {"a", "\x01bc", "d"}}
	for _, perKey := range [][]string{nil, {"y"}, {"x", "y", "z"}} {
		g := newMetricGroup([]string{"x", "y", "z"}, 3, perKey...)
		c := g.NewCounter("t_total", "T.")
		ref := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "t_total", Help: "T."}, []string{"x", "y", "z"})
		for i, set := range sets {
			c.WithLabelValues(set[:]...).Add(float64(i + 1))
			ref.WithLabelValues(set[:]...).Add(float64(i + 1))
		}
		reg, refReg := prometheus.NewRegistry(), prometheus.NewRegistry()
		reg.MustRegister(c)
		refReg.MustRegister(ref)
		var got, want bytes.Buffer
		for _, side := range []struct {
			reg *prometheus.Registry
			buf *bytes.Buffer
		}{{reg, &got}, {refReg, &want}} {
			mfs, err := side.reg.Gather()
			if err != nil {
				t.Fatalf("Gather: %v", err)
			}
			if _, err := encodeMetrics(side.buf, mfs, nil, expfmt.NewFormat(expfmt.TypeTextPlain), false); err != nil {
				t.Fatalf("encodeMetrics: %v", err)
			}
		}
		if got.Len() == 0 || !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Errorf("per-key labels %v: group differs from client_golang:\n got: %s\nwant: %s", perKey, got.Bytes(), want.Bytes())
		}
	}
}

// Recording from many goroutines, with scrapes running, must lose nothing.
func TestMetricGroupConcurrentRecordAndScrape(t *testing.T) {
	f := newGroupFixture()
	var wg sync.WaitGroup
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = f.registry.Gather()
			}
		}
	}()
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for range 5000 {
				// Whole numbers, so the sums do not depend on the order of additions.
				f.apply(rng.Intn(5), rng.Intn(40), float64(rng.Intn(6)))
			}
		}()
	}
	wg.Wait()
	close(stop)
	f.compare(t)
}

func TestMetricGroupRejectsMisuse(t *testing.T) {
	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s did not panic", name)
			}
		}()
		fn()
	}
	f := newGroupFixture()
	mustPanic("too few label values", func() { f.requests.WithLabelValues("openai", "vk") })
	mustPanic("a negative counter add", func() { f.requests.WithLabelValues("openai", "vk", "prod").Add(-1) })
	mustPanic("a metric added after the first record", func() { f.group.NewCounter("t_late_total", "Late.") })
	g := newMetricGroup([]string{"x"}, 1)
	mustPanic("a repeated bucket bound", func() { g.NewHistogram("t_repeat", "Repeat.", []float64{1, 1, 2}) })
	mustPanic("a decreasing bucket bound", func() { g.NewHistogram("t_decrease", "Decrease.", []float64{2, 1}) })
	mustPanic("a NaN bucket bound", func() { g.NewHistogram("t_nan", "NaN.", []float64{1, math.NaN()}) })
}

// A label value that is not valid UTF-8 is recorded with the bad bytes replaced, on one series
// however often it comes, so the registry and the text format both still accept the output.
func TestMetricGroupReplacesInvalidUTF8(t *testing.T) {
	for _, perKey := range [][]string{nil, {"y"}} {
		g := newMetricGroup([]string{"x", "y"}, 2, perKey...)
		plain := g.NewCounter("t_plain_total", "Plain.")
		extra := g.NewCounter("t_extra_total", "Extra.", "e")
		reg := prometheus.NewRegistry()
		reg.MustRegister(plain, extra)
		for range 2 {
			plain.WithLabelValues("a\xffb", "k\xc3").Inc()
			extra.WithLabelValues("a\xffb", "k\xc3", "e\xfe").Inc()
		}
		plain.WithLabelValues("a\ufffdb", "k\ufffd").Inc()
		extra.WithLabelValues("a\ufffdb", "k\ufffd", "e\ufffd").Inc()
		mfs, err := reg.Gather()
		if err != nil {
			t.Fatalf("per-key labels %v: Gather: %v", perKey, err)
		}
		var got bytes.Buffer
		if _, err := encodeMetrics(&got, mfs, nil, expfmt.NewFormat(expfmt.TypeTextPlain), false); err != nil {
			t.Fatalf("encodeMetrics: %v", err)
		}
		want := "# HELP t_extra_total Extra.\n# TYPE t_extra_total counter\n" +
			"t_extra_total{e=\"e\ufffd\",x=\"a\ufffdb\",y=\"k\ufffd\"} 3\n" +
			"# HELP t_plain_total Plain.\n# TYPE t_plain_total counter\n" +
			"t_plain_total{x=\"a\ufffdb\",y=\"k\ufffd\"} 3\n"
		if got.String() != want {
			t.Errorf("per-key labels %v:\n got: %q\nwant: %q", perKey, got.String(), want)
		}
	}
}

// BenchmarkMetricGroupFootprint measures a group shaped like the bifrost_* metrics of unary
// traffic (23 labels, 81 series per key) against the same metrics as client_golang vectors:
// heap retained per key, and the cost of recording one request for a key that has its series.
func BenchmarkMetricGroupFootprint(b *testing.B) {
	keys := footprintKeyCount(b)
	labels := append([]string(nil), defaultBifrostLabelNames...)
	counters := []string{"b_upstream_requests_total", "b_success_requests_total", "b_input_tokens_total", "b_output_tokens_total", "b_cost_total"}
	values := func(i int, extra ...string) []string {
		out := make([]string, 0, len(labels)+1)
		for _, l := range labels {
			switch l {
			case "virtual_key_id":
				out = append(out, fmt.Sprintf("%s%012d", footprintKeyPrefix, i))
			case "virtual_key_name":
				out = append(out, "user-"+strconv.Itoa(i)+"-key")
			case "provider", "model", "method", "selected_key_id", "selected_key_name", "team_id", "team_name", "customer_id", "customer_name", "fallback_index":
				out = append(out, "value-of-"+l)
			default:
				out = append(out, "")
			}
		}
		return slices.Insert(out, len(labels), extra...)
	}
	b.Run("group", func(b *testing.B) {
		var heap float64
		var g *metricGroup
		var cs []*groupCounter
		var latency, queue, overhead, retries *groupHistogram
		record := func(i int) {
			v := values(i)
			for _, c := range cs {
				c.WithLabelValues(v...).Inc()
			}
			latency.WithLabelValues(values(i, "true")...).Observe(1.2)
			queue.WithLabelValues(v...).Observe(0.0004)
			overhead.WithLabelValues(v...).Observe(900)
			retries.WithLabelValues(v...).Observe(0)
		}
		for b.Loop() {
			g, cs, latency, queue, overhead, retries = nil, nil, nil, nil, nil, nil // the last iteration's group must not count
			before := liveHeap()
			g = newMetricGroup(labels, len(labels), "virtual_key_id", "virtual_key_name")
			for _, name := range counters {
				cs = append(cs, g.NewCounter(name, "A counter."))
			}
			latency = g.NewHistogram("b_upstream_latency_seconds", "Latency.", upstreamLatencyBuckets, "is_success")
			queue = g.NewHistogram("b_queue_wait_seconds", "Queue wait.", queueWaitBuckets)
			overhead = g.NewHistogram("b_overhead_latency_microseconds", "Overhead.", overheadLatencyBuckets)
			retries = g.NewHistogram("b_request_retries_count", "Retries.", []float64{0, 1, 2, 3, 5, 10})
			for i := range keys {
				record(i)
			}
			heap += float64(liveHeap() - before)
		}
		b.ReportMetric(0, "ns/op")
		b.ReportMetric(heap/float64(b.N)/float64(keys), "heap-B/key")
		runtime.KeepAlive(g)
	})
	b.Run("client_golang", func(b *testing.B) {
		var heap float64
		var keep []prometheus.Collector
		for b.Loop() {
			keep = nil // the last iteration's vectors must not count
			before := liveHeap()
			var cs []*prometheus.CounterVec
			for _, name := range counters {
				cs = append(cs, prometheus.NewCounterVec(prometheus.CounterOpts{Name: name, Help: "A counter."}, labels))
			}
			hist := func(name string, buckets []float64, extra ...string) *prometheus.HistogramVec {
				return prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: name, Help: "A histogram.", Buckets: buckets}, append(append([]string(nil), labels...), extra...))
			}
			latency := hist("b_upstream_latency_seconds", upstreamLatencyBuckets, "is_success")
			queue := hist("b_queue_wait_seconds", queueWaitBuckets)
			overhead := hist("b_overhead_latency_microseconds", overheadLatencyBuckets)
			retries := hist("b_request_retries_count", []float64{0, 1, 2, 3, 5, 10})
			for i := range keys {
				v := values(i)
				for _, c := range cs {
					c.WithLabelValues(v...).Inc()
				}
				latency.WithLabelValues(values(i, "true")...).Observe(1.2)
				queue.WithLabelValues(v...).Observe(0.0004)
				overhead.WithLabelValues(v...).Observe(900)
				retries.WithLabelValues(v...).Observe(0)
			}
			for _, c := range cs {
				keep = append(keep, c)
			}
			keep = append(keep, latency, queue, overhead, retries)
			heap += float64(liveHeap() - before)
		}
		b.ReportMetric(0, "ns/op")
		b.ReportMetric(heap/float64(b.N)/float64(keys), "heap-B/key")
		runtime.KeepAlive(keep)
	})
}

// BenchmarkMetricGroupRecord measures recording one request's nine metrics for a key that
// already has its series, with many keys present.
func BenchmarkMetricGroupRecord(b *testing.B) {
	keys := footprintKeyCount(b)
	labels := append([]string(nil), defaultBifrostLabelNames...)
	vals := make([][]string, keys)
	latencyVals := make([][]string, keys)
	for i := range vals {
		v := make([]string, len(labels))
		for j, l := range labels {
			switch l {
			case "virtual_key_id":
				v[j] = fmt.Sprintf("%s%012d", footprintKeyPrefix, i)
			case "provider", "model", "method", "team_id":
				v[j] = "value-of-" + l
			}
		}
		vals[i] = v
		latencyVals[i] = append(append([]string(nil), v...), "true")
	}
	b.Run("group", func(b *testing.B) {
		g := newMetricGroup(labels, len(labels), "virtual_key_id", "virtual_key_name")
		var cs []*groupCounter
		for i := range 5 {
			cs = append(cs, g.NewCounter("b_counter_"+strconv.Itoa(i), "A counter."))
		}
		latency := g.NewHistogram("b_upstream_latency_seconds", "Latency.", upstreamLatencyBuckets, "is_success")
		queue := g.NewHistogram("b_queue_wait_seconds", "Queue wait.", queueWaitBuckets)
		overhead := g.NewHistogram("b_overhead_latency_microseconds", "Overhead.", overheadLatencyBuckets)
		retries := g.NewHistogram("b_request_retries_count", "Retries.", []float64{0, 1, 2, 3, 5, 10})
		record := func(i int) {
			for _, c := range cs {
				c.WithLabelValues(vals[i]...).Inc()
			}
			latency.WithLabelValues(latencyVals[i]...).Observe(1.2)
			queue.WithLabelValues(vals[i]...).Observe(0.0004)
			overhead.WithLabelValues(vals[i]...).Observe(900)
			retries.WithLabelValues(vals[i]...).Observe(0)
		}
		for i := range keys {
			record(i)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			record(i % keys)
		}
	})
	b.Run("client_golang", func(b *testing.B) {
		var cs []*prometheus.CounterVec
		for i := range 5 {
			cs = append(cs, prometheus.NewCounterVec(prometheus.CounterOpts{Name: "b_counter_" + strconv.Itoa(i), Help: "A counter."}, labels))
		}
		hist := func(name string, buckets []float64, extra ...string) *prometheus.HistogramVec {
			return prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: name, Help: "A histogram.", Buckets: buckets}, append(append([]string(nil), labels...), extra...))
		}
		latency := hist("b_upstream_latency_seconds", upstreamLatencyBuckets, "is_success")
		queue := hist("b_queue_wait_seconds", queueWaitBuckets)
		overhead := hist("b_overhead_latency_microseconds", overheadLatencyBuckets)
		retries := hist("b_request_retries_count", []float64{0, 1, 2, 3, 5, 10})
		record := func(i int) {
			for _, c := range cs {
				c.WithLabelValues(vals[i]...).Inc()
			}
			latency.WithLabelValues(latencyVals[i]...).Observe(1.2)
			queue.WithLabelValues(vals[i]...).Observe(0.0004)
			overhead.WithLabelValues(vals[i]...).Observe(900)
			retries.WithLabelValues(vals[i]...).Observe(0)
		}
		for i := range keys {
			record(i)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			record(i % keys)
		}
	})
}
