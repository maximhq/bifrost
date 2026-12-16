package otel

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/network/proxytest"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	collectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

// TestOtelClientHTTPUsesGlobalProxy pins that the OTLP/HTTP trace exporter honours the
// global proxy when it is enabled for API traffic. It used to follow only the
// environment proxy.
func TestOtelClientHTTPUsesGlobalProxy(t *testing.T) {
	logger = bifrost.NewDefaultLogger(schemas.LogLevelError)
	set := proxytest.NewSet(t)
	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: "http://127.0.0.1:" + set.Config.Port(), EnableForAPI: true,
	}, nil))
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })

	client, err := NewOtelClientHTTP("http://203.0.113.10:4318", nil, "", true, 3*time.Second)
	if err != nil {
		t.Fatalf("NewOtelClientHTTP: %v", err)
	}
	defer client.Close()
	_ = client.Emit(context.Background(), nil)
	proxytest.AssertRoute(t, set, proxytest.Route{Proxy: "config"}, "203.0.113.10:4318", nil)
}

func TestTraceAcknowledgementHTTP(t *testing.T) {
	oldLogger := logger
	logger = testLogger{}
	t.Cleanup(func() { logger = oldLogger })
	payload, err := proto.Marshal(&collectorpb.ExportTraceServiceResponse{
		PartialSuccess: &collectorpb.ExportTracePartialSuccess{RejectedSpans: 2},
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		name            string
		status          int
		contentEncoding string
		body            []byte
		gzip            bool
		explicitGzip    bool
		wantRejected    int64
		wantAckWarning  string
		wantError       string
	}{
		{name: "empty success"},
		{name: "partial acknowledgement", body: payload, wantRejected: 2},
		{name: "gzip acknowledgement", body: payload, gzip: true, wantRejected: 2},
		{name: "explicit gzip negotiation", body: payload, gzip: true, explicitGzip: true, wantRejected: 2},
		{name: "json empty object 200 succeeds", body: []byte("{}"), wantAckWarning: "non-protobuf"},
		{name: "json partialSuccess object 200 succeeds", body: []byte(`{"partialSuccess":{}}`), wantAckWarning: "non-protobuf"},
		{name: "plain OK 200 succeeds", body: []byte("OK"), wantAckWarning: "non-protobuf"},
		{name: "html 200 succeeds", body: []byte("<html><body>ok</body></html>"), wantAckWarning: "non-protobuf"},
		{name: "unsupported encoding 200 succeeds", contentEncoding: "br", body: []byte("compressed"), wantAckWarning: "unsupported OTLP trace acknowledgement encoding"},
		{name: "oversized unsupported encoding is not reflected", contentEncoding: "br-reflected-secret-" + strings.Repeat("s", 8192), body: []byte("compressed"), wantAckWarning: "unsupported OTLP trace acknowledgement encoding"},
		{name: "over 64KiB 200 succeeds without failing export", body: make([]byte, maxTraceResponseBytes+1), gzip: true, wantAckWarning: fmt.Sprintf("OTLP trace acknowledgement exceeds %d bytes", maxTraceResponseBytes)},
		{name: "over 64KiB plain body 200 succeeds without compressed label", body: make([]byte, maxTraceResponseBytes+1), wantAckWarning: fmt.Sprintf("OTLP trace acknowledgement exceeds %d bytes", maxTraceResponseBytes)},
		{name: "non-2xx fails export", status: http.StatusBadGateway, body: []byte("bad gateway"), wantError: "502"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/x-protobuf")
				if tc.contentEncoding != "" {
					w.Header().Set("Content-Encoding", tc.contentEncoding)
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				if tc.gzip {
					w.Header().Set("Content-Encoding", "gzip")
					writer := gzip.NewWriter(w)
					_, _ = writer.Write(tc.body)
					_ = writer.Close()
					return
				}
				_, _ = w.Write(tc.body)
			}))
			t.Cleanup(receiver.Close)
			var headers map[string]string
			if tc.explicitGzip {
				headers = map[string]string{"Accept-Encoding": "gzip"}
			}
			client, err := NewOtelClientHTTP(receiver.URL, headers, "", false, time.Second)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			result, err := client.emit(t.Context(), nil)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.wantRejected, result.partialSuccess.GetRejectedSpans())
				if tc.wantAckWarning != "" {
					if tc.contentEncoding != "" {
						require.Equal(t, "unsupported OTLP trace acknowledgement encoding", result.ackWarning)
						require.NotContains(t, result.ackWarning, "reflected-secret")
					} else {
						require.Contains(t, result.ackWarning, tc.wantAckWarning)
					}
					require.LessOrEqual(t, len(result.ackWarning), maxCollectorDiagnosticBytes)
				} else {
					require.Empty(t, result.ackWarning)
				}
			}
		})
	}
}

func TestTraceAcknowledgementHTTPBoundsCompressedInput(t *testing.T) {
	oldLogger := logger
	logger = testLogger{}
	t.Cleanup(func() { logger = oldLogger })
	var member bytes.Buffer
	writer := gzip.NewWriter(&member)
	require.NoError(t, writer.Close())
	var tail bytes.Buffer
	tailPayload, err := proto.Marshal(&collectorpb.ExportTraceServiceResponse{
		PartialSuccess: &collectorpb.ExportTracePartialSuccess{RejectedSpans: 1},
	})
	require.NoError(t, err)
	tailWriter := gzip.NewWriter(&tail)
	_, err = tailWriter.Write(tailPayload)
	require.NoError(t, err)
	require.NoError(t, tailWriter.Close())

	// Exceed both maxTraceResponseBytes (64 KiB) and 4 MiB of compressed input while keeping
	// the decompressed payload to a tiny 4-byte OTLP acknowledgement.
	for _, minCompressedBytes := range []int{maxTraceResponseBytes + 1, (4 << 20) + 1} {
		encoded := append(bytes.Repeat(member.Bytes(), minCompressedBytes/member.Len()+1), tail.Bytes()...)
		for _, headers := range []map[string]string{nil, {"Accept-Encoding": "gzip"}} {
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Encoding", "gzip")
				w.(http.Flusher).Flush()
				_, _ = w.Write(encoded)
			}))
			t.Cleanup(receiver.Close)
			client, err := NewOtelClientHTTP(receiver.URL, headers, "", false, 5*time.Second)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			result, err := client.emit(t.Context(), nil)
			require.NoError(t, err, "oversized compressed 2xx ack must not fail the export")
			require.Zero(t, result.partialSuccess.GetRejectedSpans())
			require.Equal(t, fmt.Sprintf("OTLP trace acknowledgement exceeds %d bytes", maxTraceResponseBytes), result.ackWarning)
		}
	}
}

type traceAckTransport struct {
	payload string
}

func (t traceAckTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(t.payload)),
	}, nil
}

func BenchmarkHTTPTraceAcknowledgement(b *testing.B) {
	oldLogger := logger
	logger = testLogger{}
	b.Cleanup(func() { logger = oldLogger })
	client := &OtelClientHTTP{
		client:   &http.Client{Transport: traceAckTransport{}},
		endpoint: "http://collector.test/v1/traces",
	}
	ctx := context.Background()
	for b.Loop() {
		if err := client.Emit(ctx, nil); err != nil {
			b.Fatal(err)
		}
	}
}

const (
	locationMarker = "redirect-location-marker"
	bodyMarker     = "redirect-body-marker"
)

var redirectCodes = []int{
	http.StatusMultipleChoices,
	http.StatusMovedPermanently,
	http.StatusFound,
	http.StatusSeeOther,
	http.StatusNotModified,
	http.StatusTemporaryRedirect,
	http.StatusPermanentRedirect,
}

// redirectPair starts a target and a collector that answers every request with code, a
// Location pointing at the target and a body. Both count their requests.
func redirectPair(t *testing.T, code int) (collectorURL string, collectorHits, targetHits *atomic.Int32) {
	t.Helper()
	collectorHits, targetHits = &atomic.Int32{}, &atomic.Int32{}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
	}))
	t.Cleanup(target.Close)

	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		collectorHits.Add(1)
		w.Header().Set("Location", target.URL+"/"+locationMarker)
		w.WriteHeader(code)
		_, _ = w.Write([]byte(bodyMarker))
	}))
	t.Cleanup(collector.Close)
	return collector.URL, collectorHits, targetHits
}

func assertRedirectRefused(t *testing.T, err error, code int, collectorHits, targetHits *atomic.Int32) {
	t.Helper()
	if err == nil {
		t.Fatal("export succeeded across a redirect, want an error")
	}
	if !errors.Is(err, errRedirectRefused) {
		t.Errorf("error %q does not wrap errRedirectRefused", err)
	}
	if status := "(" + strconv.Itoa(code) + ")"; !strings.Contains(err.Error(), status) {
		t.Errorf("error %q does not name the status %s", err, status)
	}
	for _, marker := range []string{locationMarker, bodyMarker} {
		if strings.Contains(err.Error(), marker) {
			t.Errorf("error %q carries %q", err, marker)
		}
	}
	if got := targetHits.Load(); got != 0 {
		t.Errorf("redirect target saw %d requests, want 0", got)
	}
	if got := collectorHits.Load(); got != 1 {
		t.Errorf("collector saw %d requests, want exactly 1 (no retry)", got)
	}
}

func TestTraceExportRefusesRedirects(t *testing.T) {
	logger = bifrost.NewDefaultLogger(schemas.LogLevelError)
	for _, code := range redirectCodes {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			collectorURL, collectorHits, targetHits := redirectPair(t, code)

			client, err := NewOtelClientHTTP(collectorURL, nil, "", true, 3*time.Second)
			if err != nil {
				t.Fatalf("NewOtelClientHTTP: %v", err)
			}
			defer client.Close()

			assertRedirectRefused(t, client.Emit(context.Background(), nil), code, collectorHits, targetHits)
		})
	}
}
