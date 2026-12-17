package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/traceingest"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// langfuseAuth is the header a Langfuse SDK sends: Basic public:secret, the secret being the key.
func langfuseAuth() map[string]string {
	return map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("pk-lf-anything:"+traceTestKey)), "Content-Type": "application/json"}
}

// TestLangfuseLegacyBatchAnswers207PerEvent pins POST /api/public/ingestion: each event gets its
// own result, a malformed event does not fail the good ones, and the trace, its observation, the
// update and the score all land.
func TestLangfuseLegacyBatchAnswers207PerEvent(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	batch := `{"batch":[
		{"id":"e1","type":"trace-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"tr-1","name":"chat-app","sessionId":"s1","userId":"u1","tags":["prod"]}},
		{"id":"e2","type":"generation-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"gen-1","traceId":"tr-1","name":"llm","model":"gpt-4o","startTime":"2026-11-12T10:00:00.100Z","input":[{"role":"user","content":"hi"}]}},
		{"id":"e3","type":"generation-update","timestamp":"2026-11-12T10:00:02Z","body":{"id":"gen-1","traceId":"tr-1","endTime":"2026-11-12T10:00:01.100Z","output":"hello","usage":{"input":9,"output":3,"total":12}}},
		{"id":"e4","type":"score-create","timestamp":"2026-11-12T10:00:03Z","body":{"traceId":"tr-1","name":"helpful","value":0.8}},
		{"id":"e5","type":"span-create","timestamp":"2026-11-12T10:00:03Z","body":{"name":"no ids"}},
		{"id":"e6","type":"sdk-log","timestamp":"2026-11-12T10:00:03Z","body":{"log":"debug"}}
	],"metadata":{"sdk_name":"python"}}`
	resp := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", langfuseAuth(), []byte(batch))
	require.Equal(t, fasthttp.StatusMultiStatus, resp.Response.StatusCode(), string(resp.Response.Body()))
	var result struct {
		Successes []struct {
			ID     string `json:"id"`
			Status int    `json:"status"`
		} `json:"successes"`
		Errors []struct {
			ID     string `json:"id"`
			Status int    `json:"status"`
		} `json:"errors"`
	}
	require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &result))
	assert.Len(t, result.Successes, 5)
	assert.Equal(t, 201, result.Successes[0].Status)
	require.Len(t, result.Errors, 1)
	assert.Equal(t, "e5", result.Errors[0].ID)
	assert.Equal(t, 400, result.Errors[0].Status)

	spans, err := env.store.ListTraceSpans(ctx, "p1", "tr-1")
	require.NoError(t, err)
	require.Len(t, spans, 2)
	byID := map[string]*logstore.TraceSpan{}
	for _, span := range spans {
		byID[span.SpanID] = span
	}
	generation := byID["gen-1"]
	assert.Equal(t, "tr-1", generation.ParentSpanID)
	assert.Equal(t, "hello", generation.Output)
	assert.Equal(t, 12, generation.TotalTokens)
	assert.False(t, generation.Partial)

	require.NoError(t, env.service.FlushRollups(ctx))
	trace, err := env.store.FindTrace(ctx, "p1", "tr-1")
	require.NoError(t, err)
	assert.Equal(t, "chat-app", trace.Name)
	assert.Equal(t, "s1", trace.SessionID)
	assert.Equal(t, map[string]float64{"helpful": 0.8}, trace.ScoresParsed)
	assert.False(t, trace.InProgress, "the trace ends when its only generation has ended")
	require.NotNil(t, trace.DurationMs)
	assert.InDelta(t, 1100, *trace.DurationMs, 1)

	assert.Equal(t, fasthttp.StatusUnauthorized, env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("pk:sk-wrong"))}, []byte(batch)).Response.StatusCode())
}

// TestLangfuseOTLPScoresMediaAndTraceURL pins the rest of the Langfuse surface an SDK touches: the
// OTLP route with Basic auth, the auth check, a score posted on its own, media upload with reuse
// of a file already held, trace deletion, and the redirect of the URL get_trace_url() prints.
func TestLangfuseOTLPScoresMediaAndTraceURL(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := langfuseAuth()

	otlp := map[string]string{"Authorization": auth["Authorization"], "Content-Type": "application/x-protobuf"}
	resp := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/otel/v1/traces", otlp, otlpTestExport(t, otlpString("service.name", "would-be-a-project")))
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	spans, err := env.store.ListTraceSpans(ctx, "p1", otlpTestTrace)
	require.NoError(t, err)
	require.Len(t, spans, 3, "the key decides the project: a resource attribute does not")
	assert.Equal(t, logstore.TraceSourceLangfuse, spans[0].Source)

	projects := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/projects", auth, nil)
	require.Equal(t, fasthttp.StatusOK, projects.Response.StatusCode())
	assert.JSONEq(t, `{"data":[{"id":"p1","name":"agent","metadata":{}}]}`, string(projects.Response.Body()))
	assert.Equal(t, fasthttp.StatusUnauthorized, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/projects", nil, nil).Response.StatusCode())
	assert.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/health", nil, nil).Response.StatusCode())

	score := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/scores", auth, []byte(`{"id":"sc-1","traceId":"`+otlpTestTrace+`","observationId":"`+otlpTestLLM+`","name":"quality","value":"good","dataType":"CATEGORICAL"}`))
	require.Equal(t, fasthttp.StatusOK, score.Response.StatusCode(), string(score.Response.Body()))
	assert.JSONEq(t, `{"id":"sc-1"}`, string(score.Response.Body()))
	scores, err := env.store.ListTraceScores(ctx, "p1", otlpTestTrace)
	require.NoError(t, err)
	require.Len(t, scores, 1)
	assert.Equal(t, "good", scores[0].StringValue)
	assert.Equal(t, fasthttp.StatusBadRequest, env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/scores", auth, []byte(`{"name":"quality"}`)).Response.StatusCode())

	mediaBody := []byte(`{"traceId":"` + otlpTestTrace + `","contentType":"image/png","contentLength":9,"sha256Hash":"6oAzQ2Pu0UXf7uUeuufcPxzX0MeHn4v9IHDAYdPDP1Y=","field":"input"}`)
	media := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/media", auth, mediaBody)
	require.Equal(t, fasthttp.StatusCreated, media.Response.StatusCode(), string(media.Response.Body()))
	var created struct {
		MediaID   string  `json:"mediaId"`
		UploadURL *string `json:"uploadUrl"`
	}
	require.NoError(t, sonic.Unmarshal(media.Response.Body(), &created))
	require.NotNil(t, created.UploadURL)
	assert.True(t, strings.HasPrefix(*created.UploadURL, "http://bifrost.test/tracing/uploads/"+created.MediaID+"?token="), *created.UploadURL)
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPut, strings.TrimPrefix(*created.UploadURL, "http://bifrost.test"), map[string]string{"Content-Type": "image/png"}, []byte("png-bytes")).Response.StatusCode())
	assert.Equal(t, fasthttp.StatusNoContent, env.do(fasthttp.MethodPatch, "/tracing/langfuse/api/public/media/"+created.MediaID, auth, []byte(`{"uploadedAt":"2026-11-12T10:00:00Z","uploadHttpStatus":200}`)).Response.StatusCode())
	again := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/media", auth, mediaBody)
	require.Equal(t, fasthttp.StatusCreated, again.Response.StatusCode())
	assert.JSONEq(t, `{"mediaId":"`+created.MediaID+`","uploadUrl":null}`, string(again.Response.Body()), "a file the project already holds is not uploaded again")
	assert.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/media/"+created.MediaID, auth, nil).Response.StatusCode())

	// The dashboard serves the file back, never as a page that could run script.
	traces, err := NewTracesHandler(env.store, embeddedConfigStore{}, env.handler, logger)
	require.NoError(t, err)
	traces.RegisterRoutes(env.router)
	download := env.do(fasthttp.MethodGet, "/api/traces/uploads/"+created.MediaID, nil, nil)
	require.Equal(t, fasthttp.StatusOK, download.Response.StatusCode())
	assert.Equal(t, "png-bytes", string(download.Response.Body()))
	assert.Equal(t, "nosniff", string(download.Response.Header.Peek("X-Content-Type-Options")))

	redirect := env.do(fasthttp.MethodGet, "/tracing/langfuse/project/p1/traces/"+otlpTestTrace, nil, nil)
	assert.Equal(t, fasthttp.StatusFound, redirect.Response.StatusCode())
	assert.Contains(t, string(redirect.Response.Header.Peek("Location")), "/workspace/tracing?project=p1&trace="+otlpTestTrace)

	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodDelete, "/tracing/langfuse/api/public/traces/"+otlpTestTrace, auth, nil).Response.StatusCode())
	spans, err = env.store.ListTraceSpans(ctx, "p1", otlpTestTrace)
	require.NoError(t, err)
	assert.Empty(t, spans)
}

// A Langfuse upload id is derived from the file's SHA-256, so anyone who knows the file can compute
// the upload URL. The receiver checks the bytes against that hash, so only the file itself lands.
func TestLangfuseUploadAcceptsOnlyTheHashedBytes(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	auth := map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("pk-lf-any:"+traceTestKey))}
	real := []byte("the real image bytes")
	sum := sha256.Sum256(real)
	body := []byte(`{"traceId":"` + otlpTestTrace + `","contentType":"image/png","contentLength":20,"sha256Hash":"` + base64.StdEncoding.EncodeToString(sum[:]) + `","field":"input"}`)
	media := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/media", auth, body)
	require.Equal(t, fasthttp.StatusCreated, media.Response.StatusCode(), string(media.Response.Body()))
	var created struct {
		UploadURL string `json:"uploadUrl"`
	}
	require.NoError(t, sonic.Unmarshal(media.Response.Body(), &created))
	uploadPath := strings.TrimPrefix(created.UploadURL, "http://bifrost.test")

	forged := env.do(fasthttp.MethodPut, uploadPath, map[string]string{"Content-Type": "image/png"}, []byte("something else entirely"))
	assert.Equal(t, fasthttp.StatusBadRequest, forged.Response.StatusCode(), "bytes that do not match the hash are refused")
	ok := env.do(fasthttp.MethodPut, uploadPath, map[string]string{"Content-Type": "image/png"}, real)
	assert.Equal(t, fasthttp.StatusOK, ok.Response.StatusCode(), string(ok.Response.Body()))
}

// A media id whose first upload never came is reopened under a new id, and a later request for the
// same file finds that reopened upload: it is reused while open and not uploaded again once done.
func TestLangfuseReopenedMediaIsFoundByItsHash(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("pk-lf-any:"+traceTestKey))}
	real := []byte("an image whose first upload never came")
	sum := sha256.Sum256(real)
	hash := base64.StdEncoding.EncodeToString(sum[:])
	baseID := "lf" + strings.NewReplacer("+", "", "/", "", "=", "").Replace(hash)
	baseID = baseID[:min(len(baseID), 40)] + "-p1"
	require.NoError(t, env.store.CreateTraceUpload(ctx, &logstore.TraceUpload{ID: baseID, ProjectID: "p1", Source: logstore.TraceSourceLangfuse,
		Status: logstore.TraceUploadStatusPending, CreatedAt: time.Now().UTC().Add(-time.Hour)}))
	body := []byte(`{"traceId":"` + otlpTestTrace + `","contentType":"image/png","contentLength":38,"sha256Hash":"` + hash + `","field":"input"}`)
	request := func() (string, *string) {
		response := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/media", auth, body)
		require.Equal(t, fasthttp.StatusCreated, response.Response.StatusCode(), string(response.Response.Body()))
		var created struct {
			MediaID   string  `json:"mediaId"`
			UploadURL *string `json:"uploadUrl"`
		}
		require.NoError(t, sonic.Unmarshal(response.Response.Body(), &created))
		return created.MediaID, created.UploadURL
	}

	reopened, uploadURL := request()
	assert.NotEqual(t, baseID, reopened, "the stale upload is reopened under a new id")
	require.NotNil(t, uploadURL)
	again, uploadURL := request()
	assert.Equal(t, reopened, again, "the open reopened upload is reused")
	require.NotNil(t, uploadURL)
	uploadPath := strings.TrimPrefix(*uploadURL, "http://bifrost.test")
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPut, uploadPath, map[string]string{"Content-Type": "image/png"}, real).Response.StatusCode())
	done, uploadURL := request()
	assert.Equal(t, reopened, done, "a finished reopened upload is found by the file's hash")
	assert.Nil(t, uploadURL, "a file the project already holds is not uploaded again")
}

// An uploaded file is shown in place only when its media type is a supported one, whatever
// parameters or case the SDK sent it with: SVG and types that do not parse are downloads.
func TestUploadDispositionReadsTheMediaType(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	traces, err := NewTracesHandler(env.store, embeddedConfigStore{}, env.handler, logger)
	require.NoError(t, err)
	traces.RegisterRoutes(env.router)
	for contentType, want := range map[string]string{
		"image/png":                    "inline",
		"image/png; charset=binary":    "inline",
		"IMAGE/JPEG":                   "inline",
		"audio/mpeg":                   "inline",
		"image/svg+xml":                "attachment",
		"image/svg+xml;charset=utf-8":  "attachment",
		"Image/SVG+XML ; charset=utf8": "attachment",
		"text/html":                    "attachment",
		"image/png; =broken":           "attachment",
		"":                             "attachment",
	} {
		id := "upload-" + strings.NewReplacer("/", "-", ";", "-", " ", "", "=", "-", "+", "-").Replace(contentType) + "-" + want
		require.NoError(t, env.store.CreateTraceUpload(ctx, &logstore.TraceUpload{ID: id, ProjectID: "p1", Source: logstore.TraceSourceLangfuse,
			ContentType: contentType, Status: logstore.TraceUploadStatusDone, Data: []byte("bytes")}))
		download := env.do(fasthttp.MethodGet, "/api/traces/uploads/"+id, nil, nil)
		require.Equal(t, fasthttp.StatusOK, download.Response.StatusCode(), contentType)
		assert.Equal(t, want, string(download.Response.Header.Peek("Content-Disposition")), "content type %q", contentType)
	}
}

// The trace URL the SDK prints redirects into the dashboard under the configured base path.
func TestLangfuseTraceURLRedirectKeepsTheBasePath(t *testing.T) {
	lib.SetBasePath("/bifrost")
	t.Cleanup(func() { lib.SetBasePath("") })
	env := newTraceIngestTestEnv(t)
	redirect := env.do(fasthttp.MethodGet, "/tracing/langfuse/project/p1/traces/"+otlpTestTrace, nil, nil)
	require.Equal(t, fasthttp.StatusFound, redirect.Response.StatusCode())
	assert.Contains(t, string(redirect.Response.Header.Peek("Location")), "/bifrost/workspace/tracing?project=p1&trace="+otlpTestTrace)
}

// Deleting a trace waits for commits already queued for it, so a commit that read the trace's
// parts before the delete does not write its spans back after it.
func TestLangfuseDeleteTraceWaitsForQueuedCommits(t *testing.T) {
	ctx := context.Background()
	blocking := &blockingSpanStore{entered: make(chan struct{}), release: make(chan struct{})}
	env := newTraceIngestTestEnvOver(t, traceingest.Config{}, func(store logstore.LogStore) logstore.LogStore {
		blocking.LogStore = store
		return blocking
	})
	batch := `{"batch":[{"id":"e1","type":"trace-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"late","name":"run"}}]}`
	ingested := make(chan int, 1)
	go func() {
		ingested <- env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", langfuseAuth(), []byte(batch)).Response.StatusCode()
	}()
	<-blocking.entered
	go func() {
		time.Sleep(200 * time.Millisecond)
		close(blocking.release)
	}()
	resp := env.do(fasthttp.MethodDelete, "/tracing/langfuse/api/public/traces/late", langfuseAuth(), nil)
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	require.Equal(t, fasthttp.StatusMultiStatus, <-ingested)
	spans, err := env.store.ListTraceSpans(ctx, "p1", "late")
	require.NoError(t, err)
	assert.Empty(t, spans, "the queued commit is written before the delete, and deleted with the trace")
}

// changedSignature returns sig with its last character replaced by a different one, so the result
// never equals sig whatever characters it ends with.
func changedSignature(sig string) string {
	last := sig[len(sig)-1]
	replacement := byte('A')
	if last == 'A' {
		replacement = 'B'
	}
	return sig[:len(sig)-1] + string(replacement)
}

// The media URL a Langfuse SDK is given is fetched with no auth header, as SDKs fetch a presigned
// object-store URL: it is a signed /tracing download URL that works while dashboard auth guards the
// dashboard's own upload route, and a URL whose signature or expiry was changed, or that has
// expired, is refused.
func TestLangfuseMediaURLIsSignedAndWorksWithoutDashboardAuth(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	// The dashboard routes sit behind dashboard auth; this stand-in refuses every request to them.
	dashboardAuth := schemas.BifrostHTTPMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) { SendError(ctx, fasthttp.StatusUnauthorized, "dashboard auth required") }
	})
	traces, err := NewTracesHandler(env.store, embeddedConfigStore{}, env.handler, logger)
	require.NoError(t, err)
	traces.RegisterRoutes(env.router, dashboardAuth)
	const id = "media-signed"
	require.NoError(t, env.store.CreateTraceUpload(ctx, &logstore.TraceUpload{ID: id, ProjectID: "p1", Source: logstore.TraceSourceLangfuse,
		ContentType: "image/png", Status: logstore.TraceUploadStatusDone, Data: []byte("png-bytes")}))

	media := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/media/"+id, langfuseAuth(), nil)
	require.Equal(t, fasthttp.StatusOK, media.Response.StatusCode(), string(media.Response.Body()))
	var got struct {
		URL       string `json:"url"`
		URLExpiry string `json:"urlExpiry"`
	}
	require.NoError(t, sonic.Unmarshal(media.Response.Body(), &got))
	path, ok := strings.CutPrefix(got.URL, "http://bifrost.test")
	require.True(t, ok, got.URL)
	require.True(t, strings.HasPrefix(path, "/tracing/uploads/"+id+"?"), path)
	expiry, err := time.Parse(time.RFC3339Nano, got.URLExpiry)
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(traceDownloadWindow), expiry, time.Minute)

	download := env.do(fasthttp.MethodGet, path, nil, nil)
	require.Equal(t, fasthttp.StatusOK, download.Response.StatusCode(), string(download.Response.Body()))
	assert.Equal(t, "png-bytes", string(download.Response.Body()))
	assert.Equal(t, "nosniff", string(download.Response.Header.Peek("X-Content-Type-Options")))
	assert.Equal(t, fasthttp.StatusUnauthorized, env.do(fasthttp.MethodGet, "/api/traces/uploads/"+id, nil, nil).Response.StatusCode(),
		"the dashboard route stays behind dashboard auth")

	expires := expiry.Unix()
	signed := func(expires int64, sig string) string {
		return "/tracing/uploads/" + id + "?exp=" + strconv.FormatInt(expires, 10) + "&sig=" + sig
	}
	valid := env.handler.signDownload(id, expires)
	past := time.Now().Add(-time.Minute).Unix()
	for name, uri := range map[string]string{
		"no signature":       "/tracing/uploads/" + id,
		"changed signature":  signed(expires, changedSignature(valid)),
		"extended expiry":    signed(expires+3600, valid),
		"another upload":     "/tracing/uploads/other" + strings.TrimPrefix(signed(expires, valid), "/tracing/uploads/"+id),
		"expired":            signed(past, env.handler.signDownload(id, past)),
		"unparseable expiry": "/tracing/uploads/" + id + "?exp=soon&sig=" + valid,
	} {
		assert.Equal(t, fasthttp.StatusForbidden, env.do(fasthttp.MethodGet, uri, nil, nil).Response.StatusCode(), name)
	}
}
