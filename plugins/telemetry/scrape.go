package telemetry

import (
	"bufio"
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/valyala/fasthttp"
)

var scrapeGzipPool = sync.Pool{New: func() any { return gzip.NewWriter(nil) }}

// ServeMetrics answers one /metrics scrape with the plugin's metrics, the Go and process
// collectors, and any extra gatherers the transport merges in.
func (p *PrometheusPlugin) ServeMetrics(ctx *fasthttp.RequestCtx, extra ...prometheus.Gatherer) {
	gatherers := make(prometheus.Gatherers, 0, 2+len(extra))
	gatherers = append(gatherers, p.registry, p.systemRegistry)
	gatherers = append(gatherers, extra...)
	// The HTTP middleware reads Content-Length, which a streamed body does not have, so the size
	// is observed here once the body is written. Labels are read now: ctx is gone by then.
	values := collectPrometheusKeyValues(ctx)
	values["status"] = strconv.Itoa(fasthttp.StatusOK)
	labels := getPrometheusLabelValues(append([]string{"path", "method", "status"}, p.customLabels...), values)
	serveMetrics(ctx, gatherers, func(written int64) {
		safeObserve(p.HTTPResponseSizeBytes, float64(written), labels...)
	})
}

// serveMetrics gathers once and streams the encoded families to the response, so the body is
// never held whole in memory. Format and compression are negotiated as promhttp negotiates them.
// A failure after the first byte closes the connection instead of ending the body, so the
// scraper sees an error and never a short scrape. written, when set, gets the body size of a
// scrape that was sent whole.
func serveMetrics(ctx *fasthttp.RequestCtx, gatherer prometheus.Gatherer, written func(int64)) {
	mfs, err := gatherer.Gather()
	if err != nil {
		ctx.Error("An error has occurred while serving metrics:\n\n"+err.Error(), fasthttp.StatusInternalServerError)
		return
	}
	accept := http.Header{}
	for _, v := range ctx.Request.Header.PeekAll(fasthttp.HeaderAccept) {
		accept.Add("Accept", string(v))
	}
	format := expfmt.Negotiate(accept)
	ctx.Response.Header.SetContentType(string(format))
	compress := scrapeAcceptsGzip(ctx.Request.Header.PeekAll(fasthttp.HeaderAcceptEncoding))
	if compress {
		ctx.Response.Header.Set(fasthttp.HeaderContentEncoding, "gzip")
	}
	// fasthttp closes the read end when the response is done or the scraper is gone, which
	// fails the next write and ends the goroutine.
	pr, pw := io.Pipe()
	go func() {
		n, err := encodeMetrics(pw, mfs, format, compress)
		_ = pw.CloseWithError(err) // nil ends the body normally
		if err == nil && written != nil {
			written(n)
		}
	}()
	ctx.SetBodyStream(pr, -1)
}

// encodeMetrics writes the families to w in the negotiated format and returns the bytes written.
func encodeMetrics(w io.Writer, mfs []*dto.MetricFamily, format expfmt.Format, compress bool) (int64, error) {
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
	for i, mf := range mfs {
		if err := enc.Encode(mf); err != nil {
			return counted.n, err
		}
		mfs[i] = nil // written, so it can be collected while the rest streams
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
