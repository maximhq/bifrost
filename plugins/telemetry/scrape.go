package telemetry

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/valyala/fasthttp"
)

var scrapeGzipPool = sync.Pool{New: func() any { return gzip.NewWriter(nil) }}

// scrapeBatch is how many series of one family are converted and encoded at a time.
const scrapeBatch = 256

// scrapeFamily is one of the plugin's metric vectors, with what a scrape needs to write its header.
type scrapeFamily struct {
	name, help string
	typ        dto.MetricType
	collector  prometheus.Collector
	desc       *prometheus.Desc
}

// metricFactory registers metric vectors as promauto does and lists them, so a scrape can write
// them one family at a time instead of gathering the registry.
type metricFactory struct {
	registerer prometheus.Registerer
	auto       promauto.Factory
	families   []scrapeFamily
}

func newMetricFactory(r prometheus.Registerer) *metricFactory {
	return &metricFactory{registerer: r, auto: promauto.With(r)}
}

// GroupCounter adds a counter to g and registers it.
func (f *metricFactory) GroupCounter(g *metricGroup, name, help string, extra ...string) *groupCounter {
	c := g.NewCounter(name, help, extra...)
	f.registerer.MustRegister(c)
	f.add(name, help, dto.MetricType_COUNTER, c)
	return c
}

// GroupHistogram adds a histogram to g and registers it.
func (f *metricFactory) GroupHistogram(g *metricGroup, name, help string, buckets []float64, extra ...string) *groupHistogram {
	h := g.NewHistogram(name, help, buckets, extra...)
	f.registerer.MustRegister(h)
	f.add(name, help, dto.MetricType_HISTOGRAM, h)
	return h
}

func (f *metricFactory) NewCounterVec(opts prometheus.CounterOpts, labels []string) *prometheus.CounterVec {
	v := f.auto.NewCounterVec(opts, labels)
	f.add(prometheus.BuildFQName(opts.Namespace, opts.Subsystem, opts.Name), opts.Help, dto.MetricType_COUNTER, v)
	return v
}

func (f *metricFactory) NewGaugeVec(opts prometheus.GaugeOpts, labels []string) *prometheus.GaugeVec {
	v := f.auto.NewGaugeVec(opts, labels)
	f.add(prometheus.BuildFQName(opts.Namespace, opts.Subsystem, opts.Name), opts.Help, dto.MetricType_GAUGE, v)
	return v
}

func (f *metricFactory) NewHistogramVec(opts prometheus.HistogramOpts, labels []string) *prometheus.HistogramVec {
	v := f.auto.NewHistogramVec(opts, labels)
	f.add(prometheus.BuildFQName(opts.Namespace, opts.Subsystem, opts.Name), opts.Help, dto.MetricType_HISTOGRAM, v)
	return v
}

func (f *metricFactory) add(name, help string, typ dto.MetricType, c prometheus.Collector) {
	desc := make(chan *prometheus.Desc, 1)
	c.Describe(desc)
	f.families = append(f.families, scrapeFamily{name: name, help: help, typ: typ, collector: c, desc: <-desc})
}

// sorted returns the registered families by name, the order a scrape lists them in.
func (f *metricFactory) sorted() []scrapeFamily {
	out := append([]scrapeFamily(nil), f.families...)
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// scrapeSource is what one scrape serves.
type scrapeSource struct {
	families []scrapeFamily       // written one at a time; nil when the registry is the caller's
	registry prometheus.Gatherer  // holds the families; gathered when they cannot be written that way
	rest     prometheus.Gatherers // small sources, always gathered
}

// ServeMetrics answers one /metrics scrape with the plugin's metrics, the Go and process
// collectors, and any extra gatherers the transport merges in.
func (p *PrometheusPlugin) ServeMetrics(ctx *fasthttp.RequestCtx, extra ...prometheus.Gatherer) {
	src := scrapeSource{families: p.streamedFamilies(), registry: p.registry}
	src.rest = append(prometheus.Gatherers{p.systemRegistry}, extra...)
	// The HTTP middleware reads Content-Length, which a streamed body does not have, so the size
	// is observed here once the body is written. Labels are read now: ctx is gone by then.
	values := collectPrometheusKeyValues(ctx)
	values["status"] = strconv.Itoa(fasthttp.StatusOK)
	labels := getPrometheusLabelValues(append([]string{"path", "method", "status"}, p.customLabels...), values)
	serveMetrics(ctx, src, func(written int64) {
		safeObserve(p.HTTPResponseSizeBytes, float64(written), labels...)
	})
}

// streamedFamilies returns the plugin's families when they are all its registry holds. It
// returns nil once a caller has registered or unregistered a collector there, and the registry
// is then gathered whole.
func (p *PrometheusPlugin) streamedFamilies() []scrapeFamily {
	if len(p.scrapeFamilies) == 0 {
		return nil
	}
	known := make(map[*prometheus.Desc]struct{}, len(p.scrapeFamilies))
	for _, f := range p.scrapeFamilies {
		known[f.desc] = struct{}{}
	}
	ch := make(chan *prometheus.Desc, len(known))
	go func() {
		p.registry.Describe(ch)
		close(ch)
	}()
	n, only := 0, true
	for d := range ch {
		if _, ok := known[d]; !ok {
			only = false
		}
		n++
	}
	if !only || n != len(known) {
		return nil
	}
	return p.scrapeFamilies
}

// serveMetrics streams the scrape to the response, so the body is never held whole in memory.
// Format and compression are negotiated as promhttp negotiates them. In the text format the
// plugin's families are converted a batch of series at a time; other formats gather them first.
// A failure after the first byte closes the connection instead of ending the body, so the
// scraper sees an error and never a short scrape. written, when set, gets the body size of a
// scrape that was sent whole.
func serveMetrics(ctx *fasthttp.RequestCtx, src scrapeSource, written func(int64)) {
	accept := http.Header{}
	for _, v := range ctx.Request.Header.PeekAll(fasthttp.HeaderAccept) {
		accept.Add("Accept", string(v))
	}
	format := expfmt.Negotiate(accept)
	families, gatherers := src.families, src.rest
	if len(families) == 0 || format.FormatType() != expfmt.TypeTextPlain {
		families = nil
		if src.registry != nil {
			gatherers = append(prometheus.Gatherers{src.registry}, src.rest...)
		}
	}
	mfs, err := gatherers.Gather()
	if err != nil {
		ctx.Error("An error has occurred while serving metrics:\n\n"+err.Error(), fasthttp.StatusInternalServerError)
		return
	}
	ctx.Response.Header.SetContentType(string(format))
	compress := scrapeAcceptsGzip(ctx.Request.Header.PeekAll(fasthttp.HeaderAcceptEncoding))
	if compress {
		ctx.Response.Header.Set(fasthttp.HeaderContentEncoding, "gzip")
	}
	// fasthttp closes the read end when the response is done or the scraper is gone, which
	// fails the next write and ends the goroutine.
	pr, pw := io.Pipe()
	go func() {
		n, err := encodeMetrics(pw, mfs, families, format, compress)
		_ = pw.CloseWithError(err) // nil ends the body normally
		if err == nil && written != nil {
			written(n)
		}
	}()
	ctx.SetBodyStream(pr, -1)
}

// encodeMetrics writes the gathered families and the plugin's own families to w, merged by name,
// and returns the bytes written.
func encodeMetrics(w io.Writer, mfs []*dto.MetricFamily, families []scrapeFamily, format expfmt.Format, compress bool) (int64, error) {
	counted := &countingWriter{w: w}
	bw := bufio.NewWriterSize(counted, 32<<10)
	var out io.Writer = bw
	var zw *gzip.Writer
	if compress {
		zw = scrapeGzipPool.Get().(*gzip.Writer)
		zw.Reset(bw)
		defer func() {
			zw.Reset(nil) // drop this scrape's buffer and pipe
			scrapeGzipPool.Put(zw)
		}()
		out = zw
	}
	enc := expfmt.NewEncoder(out, format)
	skip := &headerSkipper{w: out}
	fw := familyWriter{first: enc, rest: expfmt.NewEncoder(skip, format), skip: skip}
	next := 0
	// gathered encodes the gathered families named before name, or all that are left.
	gathered := func(name string, all bool) error {
		for ; next < len(mfs) && (all || mfs[next].GetName() < name); next++ {
			if err := enc.Encode(mfs[next]); err != nil {
				return err
			}
			mfs[next] = nil // written, so it can be collected while the rest streams
		}
		return nil
	}
	for _, f := range families {
		if err := gathered(f.name, false); err != nil {
			return counted.n, err
		}
		started, err := fw.write(f)
		if err != nil {
			return counted.n, err
		}
		// A gathered family of the same name carries on under the header already written.
		if started && next < len(mfs) && mfs[next].GetName() == f.name {
			skip.reset()
			if err := fw.rest.Encode(mfs[next]); err != nil {
				return counted.n, err
			}
			mfs[next] = nil
			next++
		}
	}
	if err := gathered("", true); err != nil {
		return counted.n, err
	}
	if closer, ok := enc.(expfmt.Closer); ok {
		if err := closer.Close(); err != nil {
			return counted.n, err
		}
	}
	if zw != nil {
		if err := zw.Close(); err != nil {
			return counted.n, err
		}
	}
	err := bw.Flush()
	return counted.n, err
}

// familyWriter writes one metric vector at a time in the text format.
type familyWriter struct {
	first expfmt.Encoder // writes the HELP and TYPE lines
	rest  expfmt.Encoder // writes through skip, which drops them
	skip  *headerSkipper
	snap  []prometheus.Metric
	batch [scrapeBatch]dto.Metric
	ptrs  []*dto.Metric
}

// write encodes f's series a batch at a time and reports whether it has any. The vector is
// locked only while its series are listed, not while they are sent to the scraper.
func (fw *familyWriter) write(f scrapeFamily) (bool, error) {
	ch := make(chan prometheus.Metric, scrapeBatch)
	go func() {
		f.collector.Collect(ch)
		close(ch)
	}()
	fw.snap = fw.snap[:0]
	for m := range ch {
		fw.snap = append(fw.snap, m)
	}
	defer clear(fw.snap)
	mf := &dto.MetricFamily{Name: &f.name, Help: &f.help, Type: &f.typ}
	for start := 0; start < len(fw.snap); start += scrapeBatch {
		fw.ptrs = fw.ptrs[:0]
		for i, m := range fw.snap[start:min(start+scrapeBatch, len(fw.snap))] {
			d := &fw.batch[i]
			d.Reset()
			if err := m.Write(d); err != nil {
				return true, err
			}
			fw.ptrs = append(fw.ptrs, d)
		}
		mf.Metric = fw.ptrs
		enc := fw.first
		if start > 0 {
			fw.skip.reset()
			enc = fw.rest
		}
		if err := enc.Encode(mf); err != nil {
			return true, err
		}
	}
	return len(fw.snap) > 0, nil
}

// headerSkipper drops the comment lines a family's text starts with and passes the rest on.
type headerSkipper struct {
	w         io.Writer
	done      bool
	midHeader bool // inside a comment line that a Write ended in
}

func (s *headerSkipper) reset() { s.done, s.midHeader = false, false }

func (s *headerSkipper) Write(p []byte) (int, error) {
	n := len(p)
	for !s.done && len(p) > 0 {
		if !s.midHeader && p[0] != '#' {
			s.done = true
			break
		}
		i := bytes.IndexByte(p, '\n')
		s.midHeader = i < 0
		if i < 0 {
			return n, nil
		}
		p = p[i+1:]
	}
	if len(p) == 0 {
		return n, nil
	}
	if _, err := s.w.Write(p); err != nil {
		return 0, err
	}
	return n, nil
}

// countingWriter counts the bytes that reach w.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// scrapeAcceptsGzip reports whether gzip wins the Accept-Encoding negotiation between identity
// and gzip, offered in that order: gzip needs a strictly higher q than identity, and a top q of 0
// leaves the body uncompressed.
func scrapeAcceptsGzip(headers [][]byte) bool {
	identityQ, gzipQ := -1.0, -1.0
	for _, h := range headers {
		for _, part := range strings.Split(string(h), ",") {
			name, params, _ := strings.Cut(part, ";")
			name = strings.ToLower(strings.TrimSpace(name))
			if name == "" {
				continue
			}
			q := 1.0
			for _, param := range strings.Split(params, ";") {
				if k, v, ok := strings.Cut(strings.TrimSpace(param), "="); ok && strings.EqualFold(strings.TrimSpace(k), "q") {
					if parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
						q = parsed
					}
				}
			}
			if name == "*" || name == "identity" {
				identityQ = max(identityQ, q)
			}
			if name == "*" || name == "gzip" {
				gzipQ = max(gzipQ, q)
			}
		}
	}
	return gzipQ > identityQ && gzipQ > 0
}
